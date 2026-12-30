//go:build postgres

package reconcile

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/woodleighschool/metabasis/internal/config"
	"github.com/woodleighschool/metabasis/internal/domain"
	"github.com/woodleighschool/metabasis/internal/intent"
	"github.com/woodleighschool/metabasis/internal/testutil/testdb"
)

type fakeDirectory struct {
	user     domain.User
	resolved string
	err      error
	added    []string
	removed  []string
	addErrAt int
}

func (d *fakeDirectory) Resolve(_ context.Context, subject string) (domain.User, error) {
	d.resolved = subject
	return d.user, d.err
}

func (d *fakeDirectory) Groups(context.Context, string, map[string][]string) ([]string, error) {
	return d.user.Groups, d.err
}

func (d *fakeDirectory) AddGroupMember(_ context.Context, groupID, _ string) error {
	d.added = append(d.added, groupID)
	if len(d.added) == d.addErrAt {
		return errors.New("membership unavailable")
	}
	return d.err
}

func TestPartialFailureReportsOnlyCompletedMembershipChanges(t *testing.T) {
	t.Parallel()
	intentStore := testdb.Open(t)
	cfg := loadTestConfig(t)
	now := time.Date(2026, 9, 1, 0, 30, 0, 0, time.UTC)
	accepted := intent.Intent{Source: "freshservice", ID: "REQUEST-1", Subject: "student@example.invalid", StartsAt: now.Add(-time.Minute), EndsAt: now.Add(time.Hour)}
	if err := intentStore.UpsertIntent(t.Context(), accepted, now); err != nil {
		t.Fatal(err)
	}
	directory := &fakeDirectory{user: domain.User{Present: true, ID: "user-id", Groups: []string{"students"}}, addErrAt: 2}
	service, err := New(cfg, intentStore, directory, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	service.logger = slog.New(slog.NewJSONHandler(&logs, nil))
	service.now = func() time.Time { return now }
	result, err := service.ReconcileSubject(t.Context(), accepted.Subject)
	if err == nil || result.Error == "" {
		t.Fatalf("result = %#v, error = %v", result, err)
	}
	if len(result.Plan.AddGroups) != 3 || len(result.AddedGroups) != 1 || result.AddedGroups[0] != result.Plan.AddGroups[0] || len(result.RemovedGroups) != 0 {
		t.Fatalf("partial result = %#v", result)
	}
	if result.FailedOperation == nil || result.FailedOperation.Action != "add" || result.FailedOperation.Group != result.Plan.AddGroups[1] {
		t.Fatalf("failed membership operation = %#v", result.FailedOperation)
	}
	if !strings.Contains(logs.String(), `"current":1,"total":3`) || strings.Contains(logs.String(), `"current":3,"total":3`) {
		t.Fatalf("partial progress: %s", logs.String())
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result, err = service.ReconcileSubject(ctx, accepted.Subject)
	if err == nil || result.Error == "" || len(result.AddedGroups) != 0 {
		t.Fatalf("cancelled result = %#v, error = %v", result, err)
	}
}

func (d *fakeDirectory) RemoveGroupMember(_ context.Context, groupID, _ string) error {
	d.removed = append(d.removed, groupID)
	return d.err
}

func TestGraphFailurePersistsRetryAndRestartRecoversMissedTransition(t *testing.T) {
	t.Parallel()
	intentStore := testdb.Open(t)
	cfg := loadTestConfig(t)
	now := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	accepted := intent.Intent{
		Source: "freshservice", ID: "SR-1", Subject: "student@example.com",
		StartsAt: now.Add(time.Minute), EndsAt: now.Add(time.Hour),
	}
	if err := intentStore.UpsertIntent(t.Context(), accepted, now); err != nil {
		t.Fatalf("UpsertIntent() error = %v", err)
	}
	failingDirectory := &fakeDirectory{
		user: domain.User{Present: true, ID: "user-id", Groups: []string{"students"}},
		err:  errors.New("Graph unavailable"),
	}
	service, err := New(cfg, intentStore, failingDirectory, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	service.now = func() time.Time { return now }
	result, err := service.ReconcileSubject(t.Context(), accepted.Subject)
	if err == nil || result.Error == "" {
		t.Fatalf("ReconcileSubject() result = %+v, error = %v", result, err)
	}
	state, err := intentStore.GetState(t.Context(), accepted.Subject)
	if err != nil {
		t.Fatalf("GetState() error = %v", err)
	}
	if state.RetryCount != 1 || state.NextRetryAt == nil || !state.NextRetryAt.Equal(now.Add(30*time.Second)) {
		t.Fatalf("retry state = %+v", state)
	}
	if state.NextTransitionAt == nil || !state.NextTransitionAt.Equal(accepted.StartsAt) {
		t.Fatalf("next transition after failure = %v, want %v", state.NextTransitionAt, accepted.StartsAt)
	}

	recoveredDirectory := &fakeDirectory{
		user: domain.User{Present: true, ID: "user-id", Groups: []string{"students"}},
	}
	restarted, err := New(cfg, intentStore, recoveredDirectory, nil, nil)
	if err != nil {
		t.Fatalf("restart New() error = %v", err)
	}
	restarted.now = func() time.Time { return now.Add(2 * time.Minute) }
	var streamed []string
	restarted.SubjectDone = func(result Result) error {
		streamed = append(streamed, result.Subject)
		return nil
	}
	results, err := restarted.ReconcileAll(t.Context())
	if err != nil {
		t.Fatalf("restart ReconcileAll() error = %v", err)
	}
	if len(results) != 1 || results[0].Plan.Intents[0].Phase != intent.PhaseActive {
		t.Fatalf("restart results = %+v", results)
	}
	if !slices.Equal(streamed, []string{accepted.Subject}) {
		t.Fatalf("streamed subjects = %v", streamed)
	}
	if got, want := recoveredDirectory.added, []string{"mfa-registration", "overseas-access", "overseas-mfa"}; !slices.Equal(got, want) {
		t.Errorf("added groups = %v, want %v", got, want)
	}
	state, err = intentStore.GetState(t.Context(), accepted.Subject)
	if err != nil {
		t.Fatalf("GetState() after recovery error = %v", err)
	}
	if state.RetryCount != 0 || state.LastError != "" || state.NextRetryAt != nil {
		t.Fatalf("recovered state = %+v", state)
	}
}

func TestReconciliationIsIdempotentWhenManagedMembershipMatches(t *testing.T) {
	t.Parallel()
	intentStore := testdb.Open(t)
	cfg := loadTestConfig(t)
	now := time.Date(2026, 9, 1, 0, 30, 0, 0, time.UTC)
	accepted := intent.Intent{
		Source: "freshservice", ID: "SR-1", Subject: "staff@example.com",
		StartsAt: now.Add(-time.Minute), EndsAt: now.Add(time.Hour),
	}
	if err := intentStore.UpsertIntent(t.Context(), accepted, now); err != nil {
		t.Fatalf("UpsertIntent() error = %v", err)
	}
	directory := &fakeDirectory{user: domain.User{
		Present: true,
		ID:      "user-id",
		Groups:  []string{"overseas_access", "overseas_mfa", "staff"},
	}}
	service, err := New(cfg, intentStore, directory, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	service.now = func() time.Time { return now }
	if _, err := service.ReconcileSubject(t.Context(), accepted.Subject); err != nil {
		t.Fatalf("ReconcileSubject() error = %v", err)
	}
	if len(directory.added) != 0 || len(directory.removed) != 0 {
		t.Fatalf("Graph mutations: added=%v removed=%v", directory.added, directory.removed)
	}
}

func TestSettledStaffReconciliationPreservesUnmentionedMFAGroup(t *testing.T) {
	t.Parallel()
	intentStore := testdb.Open(t)
	cfg := loadTestConfig(t)
	now := time.Date(2026, 9, 1, 2, 0, 0, 0, time.UTC)
	accepted := intent.Intent{
		Source: "freshservice", ID: "SR-1", Subject: "staff@example.com",
		StartsAt: now.Add(-2 * time.Hour), EndsAt: now.Add(-time.Hour),
	}
	if err := intentStore.UpsertIntent(t.Context(), accepted, now); err != nil {
		t.Fatalf("UpsertIntent() error = %v", err)
	}
	directory := &fakeDirectory{user: domain.User{
		Present: true,
		ID:      "user-id",
		Groups:  []string{"overseas_access", "overseas_mfa", "staff"},
	}}
	service, err := New(cfg, intentStore, directory, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	service.now = func() time.Time { return now }
	if _, err := service.ReconcileSubject(t.Context(), accepted.Subject); err != nil {
		t.Fatalf("ReconcileSubject() error = %v", err)
	}
	if got, want := directory.added, []string{"home-access"}; !slices.Equal(got, want) {
		t.Errorf("added groups = %v, want %v", got, want)
	}
	if got, want := directory.removed, []string{"overseas-access"}; !slices.Equal(got, want) {
		t.Errorf("removed groups = %v, want %v", got, want)
	}
}

func TestReconciliationUsesLockedConnectionWithSingleConnectionPool(t *testing.T) {
	t.Parallel()
	intentStore := testdb.OpenWithMaxConnections(t, 1)
	cfg := loadTestConfig(t)
	now := time.Date(2026, 9, 1, 0, 30, 0, 0, time.UTC)
	accepted := intent.Intent{
		Source: "freshservice", ID: "SR-1", Subject: "staff@example.com",
		StartsAt: now.Add(-time.Minute), EndsAt: now.Add(time.Hour),
	}
	if err := intentStore.UpsertIntent(t.Context(), accepted, now); err != nil {
		t.Fatalf("UpsertIntent() error = %v", err)
	}
	directory := &fakeDirectory{user: domain.User{Present: true, ID: "user-id", Groups: []string{"staff"}}}
	service, err := New(cfg, intentStore, directory, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	service.now = func() time.Time { return now }
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := service.ReconcileSubject(ctx, accepted.Subject); err != nil {
		t.Fatalf("ReconcileSubject() error = %v", err)
	}
}

func TestPlanEventDoesNotModifyPersistedIntentOrGraph(t *testing.T) {
	t.Parallel()
	intentStore := testdb.Open(t)
	cfg := loadTestConfig(t)
	now := time.Date(2026, 9, 1, 0, 30, 0, 0, time.UTC)
	persisted := intent.Intent{
		Source: "freshservice", ID: "SR-1", Subject: "student@example.com",
		StartsAt: now.Add(time.Hour), EndsAt: now.Add(2 * time.Hour),
	}
	if err := intentStore.UpsertIntent(t.Context(), persisted, now); err != nil {
		t.Fatalf("UpsertIntent() error = %v", err)
	}
	directory := &fakeDirectory{user: domain.User{
		Present: true,
		ID:      "user-id",
		Groups:  []string{"overseas_access", "students"},
	}}
	service, err := New(cfg, intentStore, directory, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	service.now = func() time.Time { return now }
	hypothetical := persisted
	hypothetical.Cancelled = true
	plan, err := service.PlanEvent(t.Context(), hypothetical)
	if err != nil {
		t.Fatalf("PlanEvent() error = %v", err)
	}
	if got := plan.Intents[0].Phase; got != intent.PhaseCancelled {
		t.Errorf("planned phase = %q, want %q", got, intent.PhaseCancelled)
	}
	stored, err := intentStore.GetIntent(t.Context(), persisted.Source, persisted.ID)
	if err != nil {
		t.Fatalf("GetIntent() error = %v", err)
	}
	if stored.Cancelled || !stored.StartsAt.Equal(persisted.StartsAt) {
		t.Errorf("stored intent changed during plan: %+v", stored)
	}
	if len(directory.added) != 0 || len(directory.removed) != 0 {
		t.Fatalf("plan mutated Graph: added=%v removed=%v", directory.added, directory.removed)
	}
}

func loadTestConfig(t *testing.T) *config.Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	contents := `version: 2
connections:
  microsoft:
    type: microsoft_graph
    tenant_id: tenant
    client_id: client
    client_secret: secret
database:
  url: postgres://localhost/metabasis
webhooks:
  freshservice:
    path: /webhooks/freshservice
    bearer_token: token
identity:
  connection: microsoft
  groups:
    students: [students]
    staff: [staff]
    home_access: [home-access]
    mfa_registration: [mfa-registration]
    overseas_access: [overseas-access]
    overseas_mfa: [overseas-mfa]
rules:
  - name: students
    when: '"students" in user.groups'
    states:
      pending:
        present: [home_access, mfa_registration]
        absent: [overseas_access, overseas_mfa]
      active:
        present: [mfa_registration, overseas_access, overseas_mfa]
        absent: [home_access]
      settled:
        present: [home_access]
        absent: [mfa_registration, overseas_access, overseas_mfa]
  - name: staff
    when: '"staff" in user.groups'
    states:
      pending:
        present: [home_access]
        absent: [overseas_access]
      active:
        present: [overseas_access, overseas_mfa]
        absent: [home_access]
      settled:
        present: [home_access]
        absent: [overseas_access]
`
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}
	return cfg
}

func TestReassignedIntentSettlesItsFormerSubjectOnce(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testdb.Open(t)
	cfg := loadTestConfig(t)
	now := time.Date(2026, 9, 1, 0, 30, 0, 0, time.UTC)
	old := "old@example.invalid"
	event := intent.Intent{Source: "travel", ID: "123", Subject: old, StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour)}
	directory := &fakeDirectory{user: domain.User{Present: true, ID: "old-user", Groups: []string{"staff", "home_access"}}}
	service, err := New(cfg, db, directory, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	service.now = func() time.Time { return now }
	if err := db.UpsertIntent(ctx, event, now); err != nil {
		t.Fatal(err)
	}
	granted, err := service.ReconcileSubject(ctx, old)
	if err != nil || !slices.Contains(granted.AddedGroups, "overseas_access") {
		t.Fatalf("grant = %+v, error = %v", granted, err)
	}
	directory.user.Groups = []string{"staff", "overseas_access", "overseas_mfa"}
	event.Subject = "new@example.invalid"
	if err := db.UpsertIntent(ctx, event, now); err != nil {
		t.Fatal(err)
	}

	directory.err = errors.New("Graph unavailable")
	if _, err := service.ReconcileSubject(ctx, old); err == nil {
		t.Fatal("resolution unexpectedly succeeded")
	}
	directory.err = nil
	recovered, err := service.ReconcileSubject(ctx, old)
	if err != nil || !slices.Equal(recovered.AddedGroups, []string{"home_access"}) ||
		!slices.Equal(recovered.RemovedGroups, []string{"overseas_access"}) {
		t.Fatalf("settlement = %+v, error = %v", recovered, err)
	}
	for _, subject := range []string{old, "unrelated@example.invalid"} {
		result, err := service.ReconcileSubject(ctx, subject)
		if err != nil || len(result.AddedGroups)+len(result.RemovedGroups) != 0 {
			t.Fatalf("unexpected assertions for %s: %+v, err = %v", subject, result, err)
		}
	}
}

func TestDeleteIntentReconcilesRemainingPolicyAndRetriesSettlement(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testdb.OpenWithMaxConnections(t, 1)
	now := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	const subject = "staff@example.invalid"
	directory := &fakeDirectory{user: domain.User{Present: true, ID: "original-id", Groups: []string{"staff", "home_access"}}}
	s, err := New(loadTestConfig(t), db, directory, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return now }
	for _, source := range []string{"travel", "other"} {
		event := intent.Intent{Source: source, ID: "123", Subject: subject, StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour)}
		if err := db.UpsertIntent(ctx, event, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.ReconcileSubject(ctx, subject); err != nil {
		t.Fatal(err)
	}
	directory.user.Groups = []string{"staff", "overseas_access", "overseas_mfa"}
	directory.user.UserPrincipalName = "renamed@example.invalid"
	directory.added, directory.removed = nil, nil
	kept, err := s.DeleteIntent(ctx, "travel", "123")
	if err != nil || kept.Plan.State != "active" || len(kept.Plan.Intents) != 1 || kept.Plan.Intents[0].Source != "other" ||
		len(directory.added)+len(directory.removed) != 0 || kept.Plan.User.ID != directory.user.ID || kept.Plan.User.UserPrincipalName != directory.user.UserPrincipalName {
		t.Fatalf("after deleting one of two active intents: %+v, lookup %q, err %v", kept, directory.resolved, err)
	}
	preview, err := s.PlanDeletion(ctx, "other", "123")
	if err != nil || !slices.Equal(preview.RemoveGroups, []string{"overseas_access"}) || len(directory.removed)+len(directory.added) != 0 {
		t.Fatalf("preview = %+v, err = %v", preview, err)
	}
	directory.addErrAt = 1
	partial, err := s.DeleteIntent(ctx, "other", "123")
	if err == nil || partial.Subject != subject || partial.FailedOperation == nil {
		t.Fatalf("expected a committed delete and failed settlement: %+v, err = %v", partial, err)
	}
	if all, err := db.ListAllIntents(ctx); err != nil || len(all) != 0 {
		t.Fatalf("intents after delete = %+v, err = %v", all, err)
	}
	state, err := db.GetState(ctx, subject)
	if err != nil || state.NextRetryAt == nil || state.ManagedIdentity != directory.user.ID {
		t.Fatalf("lost pending cleanup: state = %+v, err = %v", state, err)
	}
	now = *state.NextRetryAt
	retried, err := s.ReconcileDue(ctx)
	if err != nil || len(retried) != 1 || !slices.Equal(retried[0].RemovedGroups, []string{"overseas_access"}) {
		t.Fatalf("retry = %+v, err = %v", retried, err)
	}
	if state, err := db.GetState(ctx, subject); err != nil || state.ManagedIdentity != "" || state.LastError != "" || state.NextRetryAt != nil {
		t.Fatalf("state after settlement = %+v, err = %v", state, err)
	}
}

func TestMissingAccountClearsFailureAndRetainsNextBoundary(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testdb.Open(t)
	now := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	event := intent.Intent{Source: "travel", ID: "123", Subject: "gone@example.invalid", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour)}
	if err := db.UpsertIntent(ctx, event, now); err != nil {
		t.Fatal(err)
	}
	directory := &fakeDirectory{err: errors.New("Graph unavailable")}
	s, err := New(loadTestConfig(t), db, directory, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return now }
	if _, err := s.ReconcileSubject(ctx, event.Subject); err == nil {
		t.Fatal("unexpected Graph success")
	}
	directory.err = nil
	result, err := s.ReconcileSubject(ctx, event.Subject)
	if err != nil || result.Plan.SkipReason == "" || len(directory.added)+len(directory.removed) != 0 {
		t.Fatalf("missing user = %+v, err = %v", result, err)
	}
	state, err := db.GetState(ctx, event.Subject)
	if err != nil || state.NextRetryAt != nil || state.LastError != "" || state.NextTransitionAt == nil || !state.NextTransitionAt.Equal(event.EndsAt) {
		t.Fatalf("missing user state = %+v, err = %v", state, err)
	}
	if m, err := db.CollectMetrics(ctx, now); err != nil || m.FailedSubjectCount != 0 || m.DueSubjectCount != 0 {
		t.Fatalf("alert remains active: %+v, err = %v", m, err)
	}
}

func TestMovedIntentAcrossUPNRenameKeepsAccountActive(t *testing.T) {
	for _, rename := range []struct{ from, to string }{{"z@example.invalid", "a@example.invalid"}, {"a@example.invalid", "z@example.invalid"}} {
		t.Run(rename.from, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			db := testdb.OpenWithMaxConnections(t, 1)
			now := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
			event := intent.Intent{Source: "travel", ID: "request", Subject: rename.from, StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour)}
			d := &fakeDirectory{user: domain.User{Present: true, ID: "same-id", Groups: []string{"staff", "overseas_access", "overseas_mfa"}}}
			s, err := New(loadTestConfig(t), db, d, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			s.now = func() time.Time { return now }
			old := event.Subject
			for _, name := range []string{old, rename.to} {
				event.Subject = name
				d.user.UserPrincipalName = name
				if err := db.UpsertIntent(ctx, event, now); err != nil {
					t.Fatal(err)
				}
				if _, err := s.ReconcileDue(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if len(d.added)+len(d.removed) != 0 {
				t.Fatalf("alias change modified active account: added %v, removed %v", d.added, d.removed)
			}
			if state, err := db.GetState(ctx, old); err != nil || state.NextTransitionAt != nil || state.ManagedIdentity != "" {
				t.Fatalf("former alias still scheduled: %+v, err %v", state, err)
			}
			now = event.EndsAt
			settled, err := s.ReconcileDue(ctx)
			if err != nil || len(settled) != 1 || !slices.Equal(settled[0].RemovedGroups, []string{"overseas_access"}) {
				t.Fatalf("expiry = %+v, err %v", settled, err)
			}
		})
	}
}

func TestDeletingPartiallyAppliedIntentWhileAccountUnavailable(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testdb.Open(t)
	now := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	event := intent.Intent{Source: "travel", ID: "request", Subject: "moved@example.invalid", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour)}
	if err := db.UpsertIntent(ctx, event, now); err != nil {
		t.Fatal(err)
	}
	cfg := loadTestConfig(t)
	d := &fakeDirectory{user: domain.User{Present: true, ID: "original", Groups: []string{"staff", "home_access"}}, addErrAt: 2}
	service := func() *Service {
		s, err := New(cfg, db, d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		s.now = func() time.Time { return now }
		return s
	}
	first, err := service().ReconcileSubject(ctx, event.Subject)
	if err == nil || !slices.Equal(first.AddedGroups, []string{"overseas_access"}) {
		t.Fatalf("partial grant = %+v, err %v", first, err)
	}
	d.user = domain.User{}
	deleted, err := service().DeleteIntent(ctx, event.Source, event.ID)
	if err != nil || deleted.Plan.SkipReason == "" || d.resolved != "original" {
		t.Fatalf("delete = %+v, lookup %q, err %v", deleted, d.resolved, err)
	}
	state, err := db.GetState(ctx, event.Subject)
	if err != nil || state.LastError != "" || state.NextRetryAt != nil || state.NextTransitionAt != nil || state.ManagedIdentity != "original" {
		t.Fatalf("skipped cleanup state = %+v, err %v", state, err)
	}
	manual, err := db.ListManualSettlements(ctx)
	if err != nil || len(manual) != 1 || manual[0].Subject != event.Subject || manual[0].ManagedIdentity != "original" {
		t.Fatalf("manual settlements = %+v, err %v", manual, err)
	}
	if counts, err := db.CollectMetrics(ctx, now); err != nil || counts.ManualSettlementCount != 1 {
		t.Fatalf("manual count = %d, err %v", counts.ManualSettlementCount, err)
	}
	d.user = domain.User{Present: true, ID: "original", Groups: []string{"overseas_access", "home_access"}}
	unmatched, err := service().ReconcileSubject(ctx, event.Subject)
	if err != nil || unmatched.Plan.SkipReason == "" || len(d.removed) != 0 {
		t.Fatalf("missing rule = %+v, err %v", unmatched, err)
	}
	d.user.Groups = append(d.user.Groups, "staff")
	repaired, err := service().ReconcileSubject(ctx, event.Subject)
	if err != nil || !slices.Equal(repaired.RemovedGroups, []string{"overseas_access"}) || d.resolved != "original" {
		t.Fatalf("restored account = %+v, lookup %q, err %v", repaired, d.resolved, err)
	}
	if counts, err := db.CollectMetrics(ctx, now); err != nil || counts.ManualSettlementCount != 0 {
		t.Fatalf("manual count after repair = %d, err %v", counts.ManualSettlementCount, err)
	}
}

// An account may keep its ID after a rename, and its former UPN can refer
// to a different account. Writes must go to the resolved object.
type directoryAccounts struct {
	users      map[string]domain.User
	writes     []string
	beforeRead func()
}

func (d *directoryAccounts) Resolve(_ context.Context, key string) (domain.User, error) {
	if u, ok := d.users[key]; ok {
		return u, nil
	}
	for _, u := range d.users {
		if strings.EqualFold(u.UserPrincipalName, key) {
			return u, nil
		}
	}
	return domain.User{}, nil
}
func (d *directoryAccounts) Groups(_ context.Context, id string, _ map[string][]string) ([]string, error) {
	if d.beforeRead != nil {
		d.beforeRead()
	}
	return slices.Clone(d.users[id].Groups), nil
}
func (d *directoryAccounts) AddGroupMember(_ context.Context, group, id string) error {
	d.writes = append(d.writes, id+"+"+group)
	user := d.users[id]
	user.Groups = append(user.Groups, strings.ReplaceAll(group, "-", "_"))
	d.users[id] = user
	return nil
}
func (d *directoryAccounts) RemoveGroupMember(_ context.Context, group, id string) error {
	d.writes = append(d.writes, id+"-"+group)
	user := d.users[id]
	user.Groups = slices.DeleteFunc(user.Groups, func(alias string) bool { return alias == strings.ReplaceAll(group, "-", "_") })
	d.users[id] = user
	return nil
}

func TestUPNReassignmentNeverTransfersAnOutstandingGrant(t *testing.T) {
	for _, deleted := range []bool{true, false} {
		t.Run(map[bool]string{true: "recreated", false: "renamed"}[deleted], func(t *testing.T) {
			ctx := t.Context()
			db := testdb.Open(t)
			now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
			event := intent.Intent{Source: "travel", ID: "old", Subject: "traveller@example.invalid", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour)}
			d := &directoryAccounts{users: map[string]domain.User{
				"original": {Present: true, ID: "original", UserPrincipalName: event.Subject, Groups: []string{"staff", "home_access"}},
			}}
			service, err := New(loadTestConfig(t), db, d, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			service.now = func() time.Time { return now }
			if err := db.UpsertIntent(ctx, event, now); err != nil {
				t.Fatal(err)
			}
			if _, err := service.ReconcileDue(ctx); err != nil {
				t.Fatal(err)
			}
			original := d.users["original"]
			if !slices.Contains(original.Groups, "overseas_access") {
				t.Fatal("expected initial grant")
			}
			if deleted {
				delete(d.users, "original")
			} else {
				original.UserPrincipalName = "renamed@example.invalid"
				d.users["original"] = original
			}
			d.users["replacement"] = domain.User{Present: true, ID: "replacement", UserPrincipalName: event.Subject, Groups: []string{"staff", "home_access"}}
			d.writes = nil
			if _, err := service.ReconcileSubject(ctx, event.Subject); err == nil || !strings.Contains(err.Error(), "different Entra account") || len(d.writes) != 0 {
				t.Fatalf("ambiguous owner: %v writes=%v", err, d.writes)
			}
			if _, err := service.DeleteIntent(ctx, event.Source, event.ID); err != nil {
				t.Fatal(err)
			}
			if !deleted && slices.Contains(d.users["original"].Groups, "overseas_access") {
				t.Fatal("did not settle original account")
			}
			if slices.Contains(d.users["replacement"].Groups, "overseas_access") {
				t.Fatal("transferred prior grant")
			}
			d.writes = nil
			event.ID = "new"
			if err := db.UpsertIntent(ctx, event, now); err != nil {
				t.Fatal(err)
			}
			if _, err := service.ReconcileDue(ctx); err != nil || !slices.Contains(d.writes, "replacement+overseas-access") {
				t.Fatalf("new account grant: %v writes=%v", err, d.writes)
			}
			if deleted {
				// Restoring the original account must not disturb the new grant.
				original.UserPrincipalName = "restored@example.invalid"
				d.users["original"] = original
				if _, err := service.ReconcileSubject(ctx, original.ID); err != nil || slices.Contains(d.users["original"].Groups, "overseas_access") || !slices.Contains(d.users["replacement"].Groups, "overseas_access") {
					t.Fatalf("restore: %v writes=%v", err, d.writes)
				}
			}
		})
	}
}

func TestSettledTripCannotManageTheNextUPNOwner(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testdb.Open(t)
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	trip := intent.Intent{Source: "travel", ID: "old", Subject: "staff@example.invalid", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour)}
	d := &directoryAccounts{users: map[string]domain.User{
		"original": {Present: true, ID: "original", UserPrincipalName: trip.Subject, Groups: []string{"staff", "home_access"}},
	}}
	service, err := New(loadTestConfig(t), db, d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	service.now = func() time.Time { return now }
	deliver := func(event intent.Intent) {
		t.Helper()
		if err := db.UpsertIntent(ctx, event, now); err != nil {
			t.Fatal(err)
		}
		if _, err := service.ReconcileDue(ctx); err != nil {
			t.Fatal(err)
		}
	}
	deliver(trip)
	if !slices.Contains(d.users["original"].Groups, "overseas_access") {
		t.Fatal("original trip did not grant access")
	}
	now = trip.EndsAt
	if _, err := service.ReconcileDue(ctx); err != nil || slices.Contains(d.users["original"].Groups, "overseas_access") {
		t.Fatalf("original trip did not settle: %v", err)
	}

	original := d.users["original"]
	original.UserPrincipalName = "renamed@example.invalid"
	d.users["original"] = original
	d.users["replacement"] = domain.User{Present: true, ID: "replacement", UserPrincipalName: trip.Subject, Groups: []string{"staff", "overseas_access"}}
	d.writes = nil
	if results, err := service.ReconcileAll(ctx); err != nil || len(results) != 0 {
		t.Fatalf("startup revisited settled trips: %+v, %v", results, err)
	}
	if _, err := service.ReconcileSubject(ctx, trip.Subject); err != nil {
		t.Fatal(err)
	}
	trip.Cancelled = true
	plan, err := service.PlanEvent(ctx, trip)
	if err != nil || plan.User.Present || len(plan.Intents) != 1 || plan.Intents[0].Phase != intent.PhaseCancelled || plan.SkipReason == "" {
		t.Fatalf("late cancellation plan = %+v, err %v", plan, err)
	}
	deliver(trip)
	if len(d.writes) != 0 {
		t.Fatalf("old trip changed the replacement account: %v", d.writes)
	}

	// The replacement's own trip can still use the same name.
	deliver(intent.Intent{Source: "travel", ID: "new", Subject: trip.Subject, StartsAt: now, EndsAt: now.Add(time.Hour)})
	if !slices.Equal(d.writes, []string{"replacement+overseas-mfa"}) {
		t.Fatalf("replacement grant: %v", d.writes)
	}
	d.writes = nil
	now = now.Add(time.Hour)
	if _, err := service.ReconcileDue(ctx); err != nil || !slices.Equal(d.writes, []string{"replacement+home-access", "replacement-overseas-access"}) {
		t.Fatalf("replacement settlement: %v writes=%v", err, d.writes)
	}
}

func TestMembershipReadCrossesExpiry(t *testing.T) {
	ctx := t.Context()
	db := testdb.Open(t)
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	event := intent.Intent{Source: "travel", ID: "one", Subject: "traveller@example.invalid", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Second)}
	d := &directoryAccounts{users: map[string]domain.User{
		"original": {Present: true, ID: "original", UserPrincipalName: event.Subject, Groups: []string{"staff", "home_access"}},
	}, beforeRead: func() { now = event.EndsAt }}
	service, err := New(loadTestConfig(t), db, d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	service.now = func() time.Time { return now }
	if err := db.UpsertIntent(ctx, event, now); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ReconcileDue(ctx); err != nil || len(d.writes) != 0 {
		t.Fatalf("expired grant: %v writes=%v", err, d.writes)
	}
	if state, err := db.GetState(ctx, event.Subject); err != nil || state.NextTransitionAt != nil {
		t.Fatalf("expired state: %+v, %v", state, err)
	}
}
