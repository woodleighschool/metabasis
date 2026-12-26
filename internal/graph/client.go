package graph

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"

	"github.com/woodleighschool/metabasis/internal/config"
	"github.com/woodleighschool/metabasis/internal/domain"
)

const (
	defaultBaseURL         = "https://graph.microsoft.com/v1.0"
	checkMemberGroupsLimit = 20
	requestTimeout         = 30 * time.Second
)

var errResourceNotFound = errors.New("HTTP 404 Not Found")

var graphScopes = []string{"https://graph.microsoft.com/.default"}

type tokenCredential interface {
	GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error)
}

// Client is the narrow Microsoft Graph client used by reconciliation.
type Client struct {
	baseURL    string
	httpClient *http.Client
	credential tokenCredential
}

// NewClient creates an application-authenticated Microsoft Graph client.
func NewClient(connection config.Connection) (*Client, error) {
	credential, err := azidentity.NewClientSecretCredential(
		connection.TenantID,
		connection.ClientID,
		connection.ClientSecret,
		nil,
	)
	if err != nil {
		return nil, fmt.Errorf("create Microsoft credential: %w", err)
	}
	baseURL := strings.TrimRight(connection.BaseURL, "/")
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	return &Client{baseURL: baseURL, httpClient: http.DefaultClient, credential: credential}, nil
}

// Resolve looks up an Entra user by UPN or object ID.
func (c *Client) Resolve(ctx context.Context, subject string) (domain.User, error) {
	var response struct {
		ID                string `json:"id"`
		AccountEnabled    *bool  `json:"accountEnabled"`
		UserPrincipalName string `json:"userPrincipalName"`
		MailNickname      string `json:"mailNickname"`
		DisplayName       string `json:"displayName"`
	}
	endpoint := c.baseURL + "/users/" + url.PathEscape(subject)
	query := url.Values{"$select": {"id,userPrincipalName,mailNickname,displayName,accountEnabled"}}
	if err := c.request(ctx, http.MethodGet, endpoint+"?"+query.Encode(), nil, &response); err != nil {
		if errors.Is(err, errResourceNotFound) {
			return domain.User{}, nil
		}
		return domain.User{}, fmt.Errorf("resolve Entra user %q: %w", subject, err)
	}
	if response.ID == "" {
		return domain.User{}, fmt.Errorf("resolve Entra user %q: Graph returned no ID", subject)
	}

	if response.AccountEnabled == nil {
		return domain.User{}, fmt.Errorf("resolve Entra user %q: Graph omitted accountEnabled", subject)
	}
	return domain.User{
		Present:           true,
		Disabled:          !*response.AccountEnabled,
		ID:                strings.ToLower(response.ID),
		MailNickname:      response.MailNickname,
		UserPrincipalName: response.UserPrincipalName,
		DisplayName:       response.DisplayName,
	}, nil
}

// Groups returns the configured aliases the user belongs to.
func (c *Client) Groups(ctx context.Context, id string, groupAliases map[string][]string) ([]string, error) {
	groupIDs, aliasesByID := prepareGroupAliases(groupAliases)
	memberships, err := c.checkMemberGroups(ctx, id, groupIDs)
	if err != nil {
		return nil, err
	}
	groups := make(map[string]struct{})
	for _, groupID := range memberships {
		for _, alias := range aliasesByID[groupID] {
			groups[alias] = struct{}{}
		}
	}
	return sortedSet(groups), nil
}

// AddGroupMember adds a user to a group.
func (c *Client) AddGroupMember(ctx context.Context, groupID, userID string) error {
	body := map[string]string{"@odata.id": c.baseURL + "/directoryObjects/" + url.PathEscape(userID)}
	endpoint := c.baseURL + "/groups/" + url.PathEscape(groupID) + "/members/$ref"
	if err := c.request(ctx, http.MethodPost, endpoint, body, nil); err != nil {
		return fmt.Errorf("add Entra group member: %w", err)
	}
	return nil
}

// RemoveGroupMember removes a user from a group.
func (c *Client) RemoveGroupMember(ctx context.Context, groupID, userID string) error {
	endpoint := c.baseURL + "/groups/" + url.PathEscape(groupID) + "/members/" + url.PathEscape(userID) + "/$ref"
	if err := c.request(ctx, http.MethodDelete, endpoint, nil, nil); err != nil {
		return fmt.Errorf("remove Entra group member: %w", err)
	}
	return nil
}

func (c *Client) checkMemberGroups(ctx context.Context, userID string, groupIDs []string) ([]string, error) {
	var memberships []string
	for batch := range slices.Chunk(groupIDs, checkMemberGroupsLimit) {
		var response struct {
			Value []string `json:"value"`
		}
		endpoint := c.baseURL + "/users/" + url.PathEscape(userID) + "/checkMemberGroups"
		if err := c.request(ctx, http.MethodPost, endpoint, map[string][]string{"groupIds": batch}, &response); err != nil {
			return nil, fmt.Errorf("check Entra group memberships: %w", err)
		}
		if response.Value == nil {
			return nil, errors.New("check Entra group memberships: Graph returned no collection")
		}
		for _, id := range response.Value {
			id = strings.ToLower(id)
			if !slices.Contains(batch, id) {
				return nil, errors.New("check Entra group memberships: Graph returned an unrequested group")
			}
			memberships = append(memberships, id)
		}
	}
	return memberships, nil
}

func (c *Client) request(ctx context.Context, method, endpoint string, body any, response any) error {
	// Authentication and the request share a deadline while the caller
	// holds the subject lock.
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode Graph request: %w", err)
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return fmt.Errorf("create Graph request: %w", err)
	}
	token, err := c.credential.GetToken(ctx, policy.TokenRequestOptions{Scopes: graphScopes})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if authErr, ok := errors.AsType[*azidentity.AuthenticationFailedError](err); ok && authErr.RawResponse != nil {
			return fmt.Errorf("authenticate Graph request: Entra HTTP %d", authErr.RawResponse.StatusCode)
		}
		return errors.New("authenticate Graph request: failed to acquire an access token")
	}
	request.Header.Set("Authorization", "Bearer "+token.Token)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	httpResponse, err := c.httpClient.Do(request)
	if err != nil {
		return fmt.Errorf("send Graph request: %w", err)
	}
	defer func() { _ = httpResponse.Body.Close() }()
	// A proxy or a misconfigured endpoint can also return 404.
	if httpResponse.StatusCode == http.StatusNotFound {
		var failure struct {
			Error struct{ Code string }
		}
		if err := json.NewDecoder(io.LimitReader(httpResponse.Body, 8192)).Decode(&failure); err == nil {
			switch failure.Error.Code {
			case "Request_ResourceNotFound", "ResourceNotFound":
				return errResourceNotFound
			}
		}
	}
	if httpResponse.StatusCode < 200 || httpResponse.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d %s", httpResponse.StatusCode, http.StatusText(httpResponse.StatusCode))
	}
	if response == nil {
		_, _ = io.Copy(io.Discard, httpResponse.Body)
		return nil
	}
	if httpResponse.StatusCode != http.StatusOK {
		return fmt.Errorf("expected Graph data, received HTTP %d", httpResponse.StatusCode)
	}
	if err := json.NewDecoder(httpResponse.Body).Decode(response); err != nil {
		return fmt.Errorf("decode Graph response: %w", err)
	}
	return nil
}

func prepareGroupAliases(groupAliases map[string][]string) ([]string, map[string][]string) {
	aliasesByID := make(map[string][]string)
	for alias, groupIDs := range groupAliases {
		for _, groupID := range groupIDs {
			id := strings.ToLower(groupID)
			aliasesByID[id] = append(aliasesByID[id], alias)
		}
	}
	groupIDs := make([]string, 0, len(aliasesByID))
	for groupID, aliases := range aliasesByID {
		slices.Sort(aliases)
		aliasesByID[groupID] = slices.Compact(aliases)
		groupIDs = append(groupIDs, groupID)
	}
	slices.Sort(groupIDs)
	return groupIDs, aliasesByID
}

func sortedSet(values map[string]struct{}) []string {
	result := make([]string, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	slices.Sort(result)
	return result
}
