package graph

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

type staticCredential struct{}

func (staticCredential) GetToken(ctx context.Context, _ policy.TokenRequestOptions) (azcore.AccessToken, error) {
	if _, ok := ctx.Deadline(); !ok {
		return azcore.AccessToken{}, errors.New("unbounded token acquisition")
	}
	return azcore.AccessToken{Token: "test-token", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

func TestClientResolvesAliasesAndMutatesGroupMembership(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var mutations []string
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if got, want := request.Header.Get("Authorization"), "Bearer test-token"; got != want {
			t.Errorf("Authorization = %q, want %q", got, want)
		}
		switch request.Method + " " + request.URL.Path {
		case "GET /v1.0/users/student@example.com":
			if !strings.Contains(request.URL.Query().Get("$select"), "accountEnabled") {
				t.Error("user request did not select accountEnabled")
			}
			_ = json.NewEncoder(response).Encode(map[string]any{
				"accountEnabled":    false,
				"id":                "user-id",
				"userPrincipalName": "student@example.com",
				"mailNickname":      "student",
				"displayName":       "Example Student",
			})
		case "POST /v1.0/users/user-id/checkMemberGroups":
			var body struct {
				GroupIDs []string `json:"groupIds"`
			}
			if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
				t.Errorf("decode checkMemberGroups body: %v", err)
			}
			if got, want := body.GroupIDs, []string{"managed-access", "staff-group", "student-group"}; !slices.Equal(got, want) {
				t.Errorf("groupIds = %v, want %v", got, want)
			}
			_ = json.NewEncoder(response).Encode(map[string][]string{"value": {"STUDENT-GROUP", "managed-access"}})
		case "POST /v1.0/groups/managed-access/members/$ref":
			mu.Lock()
			mutations = append(mutations, "add")
			mu.Unlock()
			response.WriteHeader(http.StatusNoContent)
		case "DELETE /v1.0/groups/managed-access/members/user-id/$ref":
			mu.Lock()
			mutations = append(mutations, "remove")
			mu.Unlock()
			response.WriteHeader(http.StatusNoContent)
		default:
			http.Error(response, "unexpected route", http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	client := &Client{baseURL: server.URL + "/v1.0", httpClient: server.Client(), credential: staticCredential{}}

	user, err := client.Resolve(t.Context(), "student@example.com")
	if err != nil {
		t.Fatal(err)
	}
	groups, err := client.Groups(t.Context(), user.ID, map[string][]string{
		"students":        {"student-group"},
		"staff":           {"staff-group"},
		"overseas_access": {"managed-access"},
	},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !user.Present || !user.Disabled {
		t.Fatalf("disabled user = %+v", user)
	}
	if got, want := groups, []string{"overseas_access", "students"}; !slices.Equal(got, want) {
		t.Errorf("User.Groups = %v, want %v", got, want)
	}
	if err := client.AddGroupMember(t.Context(), "managed-access", "user-id"); err != nil {
		t.Fatalf("AddGroupMember() error = %v", err)
	}
	if err := client.RemoveGroupMember(t.Context(), "managed-access", "user-id"); err != nil {
		t.Fatalf("RemoveGroupMember() error = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if got, want := mutations, []string{"add", "remove"}; !slices.Equal(got, want) {
		t.Errorf("mutations = %v, want %v", got, want)
	}
}

func TestMembershipBatchRequiresACompleteCollection(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		status int
		body   string
		valid  bool
	}{
		{"empty", http.StatusOK, `{"value":[]}`, true},
		{"missing", http.StatusOK, `{}`, false},
		{"null", http.StatusOK, `{"value":null}`, false},
		{"no content", http.StatusNoContent, "", false},
		{"unexpected group", http.StatusOK, `{"value":["unrelated"]}`, false},
		{"remote error", http.StatusForbidden, `{"error":{"message":"private response"}}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			t.Cleanup(server.Close)
			client := &Client{baseURL: server.URL, httpClient: server.Client(), credential: staticCredential{}}
			_, err := client.checkMemberGroups(t.Context(), "user", []string{"staff"})
			if (err == nil) != test.valid || err != nil && strings.Contains(err.Error(), "private response") {
				t.Fatalf("membership error = %v", err)
			}
		})
	}
}

func TestOnlyMissingUsersAreAbsent(t *testing.T) {
	t.Parallel()
	const missing = `{"error":{"code":"Request_ResourceNotFound","message":"private response"}}`
	for _, test := range []struct {
		name   string
		status int
		body   string
		absent bool
	}{
		{"missing user", 404, missing, true},
		{"bad endpoint", 404, "not found", false},
		{"forbidden", 403, missing, false},
		{"unknown account status", 200, `{"id":"id"}`, false},
		{"missing membership endpoint", 200, `{"id":"id","accountEnabled":true}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method == http.MethodPost {
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(missing))
					return
				}
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			t.Cleanup(server.Close)
			client := &Client{baseURL: server.URL, httpClient: server.Client(), credential: staticCredential{}}
			user, err := client.Resolve(t.Context(), "example")
			if err == nil && user.Present {
				_, err = client.Groups(t.Context(), user.ID, map[string][]string{"staff": {"group"}})
			}
			if (err == nil) != test.absent || test.absent && user.Present || err != nil && strings.Contains(err.Error(), "private response") {
				t.Fatalf("user = %+v, error = %v", user, err)
			}
		})
	}
}
