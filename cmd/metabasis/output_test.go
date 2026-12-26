package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/woodleighschool/metabasis/internal/intent"
	"github.com/woodleighschool/metabasis/internal/planner"
	"github.com/woodleighschool/metabasis/internal/reconcile"
	"github.com/woodleighschool/metabasis/internal/store"
)

func TestApplyReportPreservesPartialOutcomeAndWholeRunTotals(t *testing.T) {
	results := []reconcile.Result{
		{Subject: "unchanged@example.invalid", Plan: &planner.Plan{
			Subject: "unchanged@example.invalid", Rule: "students", State: planner.StateActive,
			Intents:       []planner.IntentPhase{{Source: "freshservice", ID: "SR-1", Phase: intent.PhaseActive}},
			PresentGroups: []string{"allow_overseas"}, CurrentGroups: []string{"allow_overseas", "students"},
		}},
		{
			Subject: "student@example.invalid",
			Plan: &planner.Plan{
				Rule: "students", State: planner.StateActive,
				Intents:       []planner.IntentPhase{{Source: "freshservice", ID: "SR-2", Phase: intent.PhaseActive}},
				PresentGroups: []string{"allow_overseas", "force_mfa"}, AbsentGroups: []string{"block_outside_australia"},
				CurrentGroups: []string{"block_outside_australia", "students"},
				AddGroups:     []string{"allow_overseas", "force_mfa"}, RemoveGroups: []string{"block_outside_australia"},
			},
			AddedGroups:     []string{"allow_overseas"},
			FailedOperation: &reconcile.MembershipOperation{Action: "add", Group: "force_mfa"},
			Error:           "add group force_mfa: membership unavailable",
		},
	}
	var output bytes.Buffer
	runErr := errors.New("membership unavailable")
	if err := writeApplyReport(&output, true, results, runErr); err != nil {
		t.Fatal(err)
	}
	var report applyReport
	if err := json.Unmarshal(output.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Error == "" || len(report.Subjects) != 2 || report.Totals.Subjects != 2 || report.Totals.Failed != 1 || report.Totals.Unchanged != 1 || report.Totals.Added != 1 {
		t.Fatalf("report = %#v", report)
	}
	failed := report.Subjects[1]
	if len(failed.Plan.AddGroups) != 2 || len(failed.AddedGroups) != 1 || failed.FailedOperation.Group != "force_mfa" {
		t.Fatalf("partial result = %#v", failed)
	}
	output.Reset()
	stream := &commandOutput{out: io.Discard}
	for _, result := range results {
		if err := stream.subjectDone(&output, result, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeApplyReport(&output, false, results, runErr); err != nil {
		t.Fatal(err)
	}
	text := output.String()
	for _, want := range []string{
		"student@example.invalid:", "+ allow_overseas", "add group force_mfa: membership unavailable",
		"Not attempted: remove block_outside_australia", "2 subjects, 1 unchanged, 1 failed", "1 added, 0 removed",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q: %s", want, text)
		}
	}
	if strings.Contains(text, "unchanged@example.invalid") || strings.Count(text, "force_mfa") != 1 {
		t.Fatalf("incorrect partial result: %s", text)
	}
	output.Reset()
	if err := stream.subjectDone(&output, results[0], true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "unchanged@example.invalid: unchanged (all membership assertions satisfied)") {
		t.Fatalf("single-subject result: %s", output.String())
	}
}

func TestEventPreviewDistinguishesProposedAndSatisfiedMemberships(t *testing.T) {
	next := time.Date(2026, 9, 27, 8, 0, 0, 0, time.UTC)
	plan := planner.Plan{
		Subject: "student@example.invalid", Rule: "students", State: planner.StateActive,
		Intents: []planner.IntentPhase{
			{Source: "freshservice", ID: "SR-123", Phase: intent.PhaseActive},
			{Source: "freshservice", ID: "SR-456", Phase: intent.PhasePending},
		},
		PresentGroups: []string{"allow_overseas", "force_mfa"}, AbsentGroups: []string{"block_outside_australia", "guests"},
		CurrentGroups: []string{"allow_overseas", "block_outside_australia", "students"},
		AddGroups:     []string{"force_mfa"}, RemoveGroups: []string{"block_outside_australia"}, NextTransition: &next,
	}
	var output bytes.Buffer
	if err := writePlan(&output, false, intent.Intent{Source: "freshservice", ID: "SR-123"}, plan, nil); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Rule: students", "State: active", "Event: freshservice/SR-123 (active)", "allow_overseas: already present",
		"Intent: freshservice/SR-456 (pending)", "force_mfa: absent → present", "block_outside_australia: present → absent", "guests: already absent",
		"Preserved: students", "Next transition: 2026-09-27T08:00:00Z", "event preview",
	} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("missing %q: %s", want, output.String())
		}
	}
	header, body, _ := strings.Cut(output.String(), "\n")
	if !strings.HasPrefix(header, "→ ") || strings.Count(body, "→") != 2 {
		t.Fatalf("unexpected preview or transition: %s", output.String())
	}
}

func TestDeletePreviewAndCommittedFailureAreDistinct(t *testing.T) {
	var output bytes.Buffer
	const subject = "staff@example.invalid"
	report := deleteReport{Source: "freshservice", ID: "SR-7", Plan: &planner.Plan{Subject: subject}}
	if err := writeDeletion(&output, false, report); err != nil {
		t.Fatal(err)
	}
	if text := output.String(); !strings.HasPrefix(text, "→ ") || !strings.Contains(text, "would delete freshservice/SR-7") || !strings.Contains(text, "No membership changes") || strings.Contains(text, "✓") {
		t.Fatalf("unprocessed preview: %s", text)
	}
	output.Reset()
	report.Plan = nil
	report.Deleted = true
	report.Result = &reconcile.Result{Subject: subject, Error: "directory unavailable"}
	if err := writeDeletion(&output, false, report); err != nil {
		t.Fatal(err)
	}
	if text := output.String(); !strings.HasPrefix(text, "✓ Deleted freshservice/SR-7\n✗ "+subject) || !strings.Contains(text, "directory unavailable") {
		t.Fatalf("committed deletion and failed cleanup: %s", text)
	}
}

func TestPlanReportDoesNotInventAPlanAfterFailure(t *testing.T) {
	var output bytes.Buffer
	if err := writePlan(&output, true, intent.Intent{}, planner.Plan{}, errors.New("directory unavailable")); err != nil {
		t.Fatal(err)
	}
	var report planReport
	if err := json.Unmarshal(output.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Plan != nil || report.Error != "directory unavailable" {
		t.Fatalf("report = %#v", report)
	}
}

func TestEmptyApplyReportKeepsTotalsAndArray(t *testing.T) {
	var output bytes.Buffer
	if err := writeApplyReport(&output, true, nil, nil); err != nil {
		t.Fatal(err)
	}
	var report applyReport
	if err := json.Unmarshal(output.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Subjects == nil || len(report.Subjects) != 0 || report.Totals.Subjects != 0 {
		t.Fatalf("empty selection = %#v", report)
	}
}

func TestIntentListJSONIncludesCurrentPhases(t *testing.T) {
	now := time.Date(2026, 9, 23, 0, 0, 0, 0, time.UTC)
	intents := []intent.Intent{
		{ID: "pending", StartsAt: now.Add(time.Hour), EndsAt: now.Add(2 * time.Hour)},
		{ID: "active", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour)},
	}
	var output bytes.Buffer
	if err := writeIntents(&output, true, intents, now); err != nil {
		t.Fatal(err)
	}
	var report struct {
		Intents []struct {
			ID    string       `json:"id"`
			Phase intent.Phase `json:"phase"`
		} `json:"intents"`
	}
	if err := json.Unmarshal(output.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Intents) != 2 || report.Intents[0].Phase != intent.PhasePending || report.Intents[1].Phase != intent.PhaseActive {
		t.Fatalf("intent phases = %#v", report.Intents)
	}
}

func TestHumanReportsEscapeControlsAndKeepPrintableText(t *testing.T) {
	accepted := intent.Intent{Source: "webhook", ID: "request\t2", Subject: "Zoë\x1b[31m\n@example.invalid"}
	plan := planner.Plan{Subject: accepted.Subject, Rule: "équipe", PresentGroups: []string{"MFA\nrequired"}, AddGroups: []string{"MFA\nrequired"}}
	for name, render := range map[string]func(*bytes.Buffer) error{
		"plan": func(out *bytes.Buffer) error { return writePlan(out, false, accepted, plan, nil) },
		"apply": func(out *bytes.Buffer) error {
			result := reconcile.Result{Subject: accepted.Subject, Plan: &plan, Error: "failed\x1b[0m"}
			if err := (&commandOutput{out: io.Discard}).subjectDone(out, result, true); err != nil {
				return err
			}
			return writeApplyReport(out, false, []reconcile.Result{result}, errors.New("failed"))
		},
		"list": func(out *bytes.Buffer) error { return writeIntents(out, false, []intent.Intent{accepted}, time.Time{}) },
		"show": func(out *bytes.Buffer) error {
			return writeIntent(out, false, accepted, store.State{LastError: "failed\r\n"}, time.Time{})
		},
	} {
		t.Run(name, func(t *testing.T) {
			var output bytes.Buffer
			if err := render(&output); err != nil {
				t.Fatal(err)
			}
			for _, b := range output.Bytes() {
				if b == 0x7f || b < 32 && b != '\n' {
					t.Fatalf("report contains terminal controls: %q", output.String())
				}
			}
			if !strings.Contains(output.String(), "Zoë\\x1b[31m\\n@example.invalid") {
				t.Fatalf("subject was not safely represented: %q", output.String())
			}
		})
	}
}
