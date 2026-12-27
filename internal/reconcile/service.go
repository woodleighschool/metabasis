package reconcile

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/woodleighschool/metabasis/internal/config"
	"github.com/woodleighschool/metabasis/internal/domain"
	"github.com/woodleighschool/metabasis/internal/intent"
	"github.com/woodleighschool/metabasis/internal/metrics"
	"github.com/woodleighschool/metabasis/internal/planner"
	"github.com/woodleighschool/metabasis/internal/store"
)

// Directory is the consumer-owned boundary for Entra identity and membership operations.
type Directory interface {
	Resolve(context.Context, string) (domain.User, error)
	Groups(context.Context, string, map[string][]string) ([]string, error)
	AddGroupMember(context.Context, string, string) error
	RemoveGroupMember(context.Context, string, string) error
}

// Result describes one subject reconciliation attempt.
type Result struct {
	Subject         string               `json:"subject"`
	Plan            *planner.Plan        `json:"plan,omitempty"`
	Error           string               `json:"error,omitempty"`
	AddedGroups     []string             `json:"added_groups"`
	RemovedGroups   []string             `json:"removed_groups"`
	FailedOperation *MembershipOperation `json:"failed_operation,omitempty"`
}

// MembershipOperation identifies a membership write that did not complete successfully.
type MembershipOperation struct {
	Action string `json:"action"`
	Group  string `json:"group"`
}

// Service derives and applies explicit group membership assertions for subjects.
type Service struct {
	// SubjectDone, when set, receives each subject's result as it finishes
	// within ReconcileAll or ReconcileDue.
	SubjectDone func(Result) error

	logger    *slog.Logger
	config    *config.Config
	store     *store.Store
	directory Directory
	metrics   *metrics.Recorder
	now       func() time.Time
}

// New creates a reconciliation service from validated configuration and concrete state.
func New(cfg *config.Config, intentStore *store.Store, directory Directory, recorder *metrics.Recorder, logger *slog.Logger) (*Service, error) {
	if cfg == nil || intentStore == nil || directory == nil {
		return nil, fmt.Errorf("config, store, and directory are required")
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Service{logger: logger, config: cfg, store: intentStore, directory: directory, metrics: recorder, now: time.Now}, nil
}

// ReconcileAll includes pending settlements.
func (s *Service) ReconcileAll(ctx context.Context) ([]Result, error) {
	done := s.stage(ctx, "Loading accepted subjects")
	subjects, err := s.store.ListSubjects(ctx)
	done(err, "detail", count(len(subjects), "subject"))
	if err != nil {
		return nil, err
	}
	return s.reconcileSubjects(ctx, subjects)
}

// ReconcileDue reconciles subjects whose transition or retry is due.
func (s *Service) ReconcileDue(ctx context.Context) ([]Result, error) {
	done := s.stage(ctx, "Loading due subjects")
	subjects, err := s.store.ListSubjectsDue(ctx, s.now().UTC())
	done(err, "detail", count(len(subjects), "subject"))
	if err != nil {
		return nil, err
	}
	return s.reconcileSubjects(ctx, subjects)
}

// ReconcileSubject derives and applies the current membership assertions.
func (s *Service) ReconcileSubject(ctx context.Context, subject string) (result Result, err error) {
	result.Subject = subject
	result.AddedGroups, result.RemovedGroups = []string{}, []string{}
	defer func() {
		if err != nil {
			result.Error = err.Error()
		}
		s.logger.InfoContext(ctx, "Subject reconciled", "subject", subject, "subject_result", true, "error", err,
			"changes", len(result.AddedGroups)+len(result.RemovedGroups))
	}()
	observedAt := time.Now()
	defer func() { s.metrics.RecordReconciliation(err, time.Since(observedAt)) }()
	done := s.stage(ctx, "Loading subject state", "subject", subject)
	defer func() { done(err) }()
	subjectSession, err := s.store.LockSubject(ctx, subject)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, subjectSession.Close()) }()
	started := s.now().UTC()
	state, err := subjectSession.GetState(ctx)
	if err != nil {
		return result, err
	}
	nextTransition := state.NextTransitionAt
	intents, err := subjectSession.ListIntents(ctx)
	if err != nil {
		return result, s.recordFailure(ctx, subjectSession, state, started, nextTransition, err)
	}
	nextTransition = nextTransitionAt(intents, started)
	done(nil, "detail", count(len(intents), "intent"))
	done = s.stage(ctx, "Resolving identity", "subject", subject)
	user, policy, err := s.resolve(ctx, subjectSession, state, intents)
	if err != nil {
		return result, s.recordFailure(ctx, subjectSession, state, started, nextTransition, err)
	}
	done(nil, "detail", user.UserPrincipalName)
	done = s.stage(ctx, "Planning memberships", "subject", subject)
	// A transition can pass while Graph or another alias holds up the read.
	started = s.now().UTC()
	nextTransition = nextTransitionAt(intents, started)
	plan, err := planner.Build(s.config, user, policy, started)
	if err != nil {
		return result, s.recordFailure(ctx, subjectSession, state, started, nextTransition, err)
	}
	result.Plan = &plan
	total := len(plan.AddGroups) + len(plan.RemoveGroups)
	done(nil, "detail", fmt.Sprintf("add %d, remove %d", len(plan.AddGroups), len(plan.RemoveGroups)))
	if user.Present && state.ManagedIdentity != user.ID && (total > 0 || state.ManagedIdentity != "" || nextTransition != nil && plan.Rule != "") {
		state.ManagedIdentity = user.ID
		if err := subjectSession.BindIdentity(ctx, user.ID, started); err != nil {
			return result, s.recordFailure(ctx, subjectSession, state, started, nextTransition, err)
		}
	}
	done = s.stage(ctx, "Applying memberships", "subject", subject, "total", total, "unit", "changes")
	for _, alias := range result.Plan.AddGroups {
		if err := s.directory.AddGroupMember(ctx, s.config.Identity.Groups[alias][0], user.ID); err != nil {
			result.FailedOperation = &MembershipOperation{Action: "add", Group: alias}
			return result, s.recordFailure(ctx, subjectSession, state, started, nextTransition, fmt.Errorf("add group %q: %w", alias, err))
		}
		result.AddedGroups = append(result.AddedGroups, alias)
		completed := len(result.AddedGroups) + len(result.RemovedGroups)
		s.logger.InfoContext(ctx, "Applying memberships", "subject", subject, "progress", true, "current", completed, "total", total, "unit", "changes", "progress_final", completed == total)
	}
	for _, alias := range result.Plan.RemoveGroups {
		if err := s.directory.RemoveGroupMember(ctx, s.config.Identity.Groups[alias][0], user.ID); err != nil {
			result.FailedOperation = &MembershipOperation{Action: "remove", Group: alias}
			return result, s.recordFailure(ctx, subjectSession, state, started, nextTransition, fmt.Errorf("remove group %q: %w", alias, err))
		}
		result.RemovedGroups = append(result.RemovedGroups, alias)
		completed := len(result.AddedGroups) + len(result.RemovedGroups)
		s.logger.InfoContext(ctx, "Applying memberships", "subject", subject, "progress", true, "current", completed, "total", total, "unit", "changes", "progress_final", completed == total)
	}
	done(nil)
	done = s.stage(ctx, "Saving reconciliation state", "subject", subject)
	// Each alias schedules its own transitions. A skipped settlement still
	// needs the original ID if an operator retries after restoring the account.
	if nextTransition == nil && plan.SkipReason == "" {
		state.ManagedIdentity = ""
	}
	if err := subjectSession.RecordSuccess(ctx, started, nextTransition, state.ManagedIdentity); err != nil {
		return result, err
	}
	return result, nil
}

func (s *Service) resolve(ctx context.Context, session *store.SubjectSession, state store.State, intents []intent.Intent) (domain.User, planner.Subject, error) {
	// A first delivery may already be expired. Once the account is released,
	// history alone must never resolve a potentially reassigned name.
	policy := planner.Subject{
		Name: state.Subject, Intents: intents,
		SettlementPending: state.ManagedIdentity != "" || state.LastSuccessAt == nil && len(intents) != 0,
	}
	if !policy.SettlementPending && nextTransitionAt(intents, s.now().UTC()) == nil {
		return domain.User{}, policy, nil
	}
	user, err := s.account(ctx, state, intents)
	if err != nil || !user.Present {
		return user, policy, err
	}
	related, err := session.LockAccount(ctx, user.ID, user.UserPrincipalName)
	if err != nil {
		return domain.User{}, policy, err
	}
	policy.Intents = append(policy.Intents, related...)
	user.Groups, err = s.directory.Groups(ctx, user.ID, s.config.Identity.Groups)
	return user, policy, err
}

func (s *Service) account(ctx context.Context, state store.State, intents []intent.Intent) (domain.User, error) {
	identity := cmp.Or(state.ManagedIdentity, state.Subject)
	user, err := s.directory.Resolve(ctx, identity)
	if err != nil || strings.EqualFold(identity, state.Subject) {
		return user, err
	}
	if user.Present && !strings.EqualFold(user.ID, identity) {
		return domain.User{}, errors.New("resolved account differs from the managed Entra user")
	}
	// Settlement always follows the original ID. Only a prospective grant
	// needs to check whether the name has acquired a different owner.
	if strings.EqualFold(state.Subject, user.UserPrincipalName) || nextTransitionAt(intents, s.now().UTC()) == nil {
		return user, nil
	}
	current, err := s.directory.Resolve(ctx, state.Subject)
	if err != nil {
		return domain.User{}, err
	}
	if !current.Present || strings.EqualFold(current.ID, identity) {
		return user, nil
	}
	// A missing account may still need cleanup, but it must not capture
	// fresh intents after the previous set was deleted or ended.
	if !user.Present && state.NextTransitionAt == nil && state.LastSuccessAt != nil && state.LastError == "" {
		return current, nil
	}
	return domain.User{}, errors.New("subject now belongs to a different Entra account; correct the outstanding intents and resubmit using the object ID")
}

// DeleteIntent commits the correction before contacting Graph. A failed
// reconciliation remains due even if the command exits between these steps.
func (s *Service) DeleteIntent(ctx context.Context, source, id string) (Result, error) {
	subject, err := s.store.DeleteIntent(ctx, source, id, s.now().UTC())
	if err != nil {
		return Result{}, err
	}
	return s.ReconcileSubject(ctx, subject)
}

// PlanDeletion previews the remaining subject policy without mutating either system.
func (s *Service) PlanDeletion(ctx context.Context, source, id string) (planner.Plan, error) {
	accepted, err := s.store.GetIntent(ctx, source, id)
	if err != nil {
		return planner.Plan{}, err
	}
	return s.preview(ctx, accepted, true)
}

// PlanEvent overlays one canonical event on persisted state without writing either system.
func (s *Service) PlanEvent(ctx context.Context, event intent.Intent) (planner.Plan, error) {
	if err := event.Validate(); err != nil {
		return planner.Plan{}, err
	}
	return s.preview(ctx, event, false)
}

func (s *Service) preview(ctx context.Context, event intent.Intent, remove bool) (result planner.Plan, runErr error) {
	done := s.stage(ctx, "Loading accepted intents")
	defer func() { done(runErr) }()
	subjectSession, err := s.store.LockSubject(ctx, event.Subject)
	if err != nil {
		return planner.Plan{}, err
	}
	defer func() { runErr = errors.Join(runErr, subjectSession.Close()) }()
	state, err := subjectSession.GetState(ctx)
	if err != nil {
		return planner.Plan{}, err
	}
	intents, err := subjectSession.ListIntents(ctx)
	if err != nil {
		return planner.Plan{}, err
	}
	sameEvent := func(i intent.Intent) bool { return i.Source == event.Source && i.ID == event.ID }
	intents = slices.DeleteFunc(intents, sameEvent)
	if !remove {
		intents = append(intents, event)
	}
	done(nil)
	done = s.stage(ctx, "Resolving identity")
	user, policy, err := s.resolve(ctx, subjectSession, state, intents)
	if err != nil {
		return planner.Plan{}, err
	}
	done(nil)
	done = s.stage(ctx, "Planning memberships")
	// A reassigned event can still appear under its former alias in storage.
	policy.Intents = slices.DeleteFunc(policy.Intents, func(i intent.Intent) bool {
		return i.Subject != event.Subject && sameEvent(i)
	})
	return planner.Build(s.config, user, policy, s.now().UTC())
}

// NextWake returns the next persisted phase boundary or retry time.
func (s *Service) NextWake(ctx context.Context) (*time.Time, error) {
	return s.store.NextWake(ctx, s.now().UTC())
}

func (s *Service) reconcileSubjects(ctx context.Context, subjects []string) ([]Result, error) {
	results := make([]Result, 0, len(subjects))
	var reconciliationErrors []error
	for _, subject := range subjects {
		if err := ctx.Err(); err != nil {
			return results, errors.Join(append(reconciliationErrors, err)...)
		}
		result, err := s.ReconcileSubject(ctx, subject)
		results = append(results, result)
		if err != nil {
			reconciliationErrors = append(reconciliationErrors, fmt.Errorf("reconcile %s: %w", subject, err))
		}
		if s.SubjectDone != nil {
			if err := s.SubjectDone(result); err != nil {
				return results, errors.Join(append(reconciliationErrors, err)...)
			}
		}
	}
	return results, errors.Join(reconciliationErrors...)
}

func (s *Service) recordFailure(
	ctx context.Context,
	subjectSession *store.SubjectSession,
	state store.State,
	attemptedAt time.Time,
	nextTransition *time.Time,
	cause error,
) error {
	if ctx.Err() != nil {
		return cause
	}
	nextRetry := attemptedAt.Add(retryDelay(
		s.config.Reconcile.RetryInitial.Duration,
		s.config.Reconcile.RetryMax.Duration,
		state.RetryCount,
	))
	if err := subjectSession.RecordFailure(ctx, attemptedAt, cause.Error(), nextTransition, nextRetry); err != nil {
		return errors.Join(cause, err)
	}
	return cause
}

func nextTransitionAt(intents []intent.Intent, now time.Time) *time.Time {
	var next *time.Time
	for _, accepted := range intents {
		transition := accepted.NextTransitionAt(now)
		if transition != nil && (next == nil || transition.Before(*next)) {
			value := *transition
			next = &value
		}
	}
	return next
}

func retryDelay(initial, maximum time.Duration, previousFailures int) time.Duration {
	delay := initial
	for range previousFailures {
		if delay >= maximum || delay > maximum/2 {
			return maximum
		}
		delay *= 2
	}
	return min(delay, maximum)
}

// count names a quantity for the live tree.
func count(n int, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return fmt.Sprintf("%d %s", n, noun)
}

// stage starts an operation and returns its completion function, which takes
// the operation error and attributes describing its result, such as a detail
// for the live tree.
func (s *Service) stage(ctx context.Context, message string, attrs ...any) func(error, ...any) {
	started := time.Now()
	s.logger.InfoContext(ctx, message, append([]any{"stage", true}, attrs...)...)
	var once sync.Once
	return func(err error, details ...any) {
		once.Do(func() {
			result := append([]any{"stage_result", true, "elapsed", time.Since(started).Round(time.Millisecond)}, attrs...)
			result = append(result, details...)
			if err != nil {
				result = append(result, "error", err)
			}
			s.logger.InfoContext(ctx, message, result...)
		})
	}
}
