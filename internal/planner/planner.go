package planner

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	"github.com/woodleighschool/metabasis/internal/config"
	"github.com/woodleighschool/metabasis/internal/domain"
	"github.com/woodleighschool/metabasis/internal/intent"
)

// IntentPhase records how an accepted intent contributes to a plan.
type IntentPhase struct {
	Source string       `json:"source"`
	ID     string       `json:"id"`
	Phase  intent.Phase `json:"phase"`
}

// State is the aggregate temporal state of a subject's accepted intents.
type State string

const (
	StatePending State = "pending"
	StateActive  State = "active"
	StateSettled State = "settled"
)

// Plan contains the explicit membership assertions for one subject.
type Plan struct {
	Subject        string        `json:"subject"`
	User           domain.User   `json:"user"`
	SkipReason     string        `json:"skip_reason,omitempty"`
	Rule           string        `json:"rule,omitempty"`
	State          State         `json:"state,omitempty"`
	Intents        []IntentPhase `json:"intents"`
	PresentGroups  []string      `json:"present_groups"`
	AbsentGroups   []string      `json:"absent_groups"`
	CurrentGroups  []string      `json:"current_groups"`
	AddGroups      []string      `json:"add_groups"`
	RemoveGroups   []string      `json:"remove_groups"`
	NextTransition *time.Time    `json:"next_transition,omitempty"`
}

// Subject can still need settlement after its last intent moves or is deleted.
type Subject struct {
	Name              string
	Intents           []intent.Intent
	SettlementPending bool
}

// Build derives membership assertions from the subject's current intents.
func Build(cfg *config.Config, user domain.User, subject Subject, now time.Time) (Plan, error) {
	if cfg == nil {
		return Plan{}, fmt.Errorf("config is required")
	}
	plan := Plan{
		Subject:       subject.Name,
		User:          user,
		Intents:       make([]IntentPhase, 0, len(subject.Intents)),
		CurrentGroups: uniqueSorted(user.Groups),
	}

	hasPending := false
	hasActive := false
	for _, accepted := range subject.Intents {
		phase := accepted.PhaseAt(now)
		plan.Intents = append(plan.Intents, IntentPhase{Source: accepted.Source, ID: accepted.ID, Phase: phase})
		if transition := accepted.NextTransitionAt(now); transition != nil &&
			(plan.NextTransition == nil || transition.Before(*plan.NextTransition)) {
			value := *transition
			plan.NextTransition = &value
		}
		switch phase {
		case intent.PhasePending:
			hasPending = true
		case intent.PhaseActive:
			hasActive = true
		case intent.PhaseEnded, intent.PhaseCancelled:
		}
	}

	slices.SortFunc(plan.Intents, func(a, b IntentPhase) int {
		return cmp.Or(cmp.Compare(a.Source, b.Source), cmp.Compare(a.ID, b.ID))
	})
	if !hasPending && !hasActive && !subject.SettlementPending {
		if len(subject.Intents) != 0 {
			plan.State = StateSettled
			plan.SkipReason = "already settled"
		}
		return plan, nil
	}
	plan.State = StateSettled
	if !user.Disabled {
		switch {
		case hasActive:
			plan.State = StateActive
		case hasPending:
			plan.State = StatePending
		}
	}
	if !user.Present {
		plan.SkipReason = "Entra user not found"
		return plan, nil
	}

	for index, program := range cfg.Programs {
		matches, err := program.Eval(user)
		if err != nil {
			return Plan{}, fmt.Errorf("evaluate rule %q: %w", cfg.Rules[index].Name, err)
		}
		if !matches {
			continue
		}
		plan.Rule = cfg.Rules[index].Name
		var assertions config.GroupAssertions
		switch plan.State {
		case StatePending:
			assertions = cfg.Rules[index].States.Pending
		case StateActive:
			assertions = cfg.Rules[index].States.Active
		case StateSettled:
			assertions = cfg.Rules[index].States.Settled
		}
		plan.PresentGroups = uniqueSorted(assertions.Present)
		plan.AbsentGroups = uniqueSorted(assertions.Absent)
		plan.AddGroups = difference(plan.PresentGroups, plan.CurrentGroups)
		plan.RemoveGroups = intersection(plan.AbsentGroups, plan.CurrentGroups)
		break
	}
	if plan.Rule == "" && subject.SettlementPending {
		plan.SkipReason = "no matching rule for a managed account, check memberships"
	}
	return plan, nil
}

func intersection(left, right []string) []string {
	result := make([]string, 0, len(left))
	for _, value := range left {
		if slices.Contains(right, value) {
			result = append(result, value)
		}
	}
	return result
}

func difference(left, right []string) []string {
	result := make([]string, 0, len(left))
	for _, value := range left {
		if !slices.Contains(right, value) {
			result = append(result, value)
		}
	}
	return result
}

func uniqueSorted(values []string) []string {
	result := slices.Clone(values)
	slices.Sort(result)
	return slices.Compact(result)
}
