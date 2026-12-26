package main

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"time"

	"github.com/woodleighschool/metabasis/internal/reconcile"
)

func TestSubjectCompletionStreamsTheOutcome(t *testing.T) {
	var report bytes.Buffer
	output := &commandOutput{out: io.Discard, activityEnabled: true}
	output.progress = newTerminalProgress(t.Context(), io.Discard, false, nil)
	defer output.stop()
	output.progress.update(activity{scope: "student@example.invalid", label: "Applying memberships", stage: true})
	err := output.subjectDone(&report, reconcile.Result{Subject: "student@example.invalid", AddedGroups: []string{"allow_overseas"}}, false)
	if err != nil || !strings.Contains(report.String(), "student@example.invalid") || !strings.Contains(report.String(), "allow_overseas") {
		t.Fatalf("streamed result: %q, %v", report.String(), err)
	}
}

func TestBulkReportCountsUnchangedSubjectsWithoutPrintingThem(t *testing.T) {
	for _, interactive := range []bool{true, false} {
		var report bytes.Buffer
		output := &commandOutput{out: io.Discard, interactive: interactive}
		if err := output.subjectDone(reportWriter{Writer: &report, output: output}, reconcile.Result{Subject: "unchanged@example.invalid"}, false); err != nil {
			t.Fatal(err)
		}
		want := ""
		if report.String() != want || output.interactive != interactive {
			t.Fatalf("interactive=%v: report %q, still interactive %v", interactive, report.String(), output.interactive)
		}
	}
}

func TestOverlappingActivitiesFinishIndependently(t *testing.T) {
	var p progressState
	p.update(activity{scope: "example", label: "First operation", stage: true})
	p.update(activity{scope: "example", label: "Second operation", stage: true})
	p.update(activity{scope: "example", label: "First operation", status: true})
	got := p.view(time.Now().Add(time.Second), 100, 28)
	if !strings.Contains(got, "Second operation") || strings.Contains(got, "First operation") {
		t.Fatal(got)
	}
	p.update(activity{scope: "example", label: "Second operation", status: true})
	if got := p.view(time.Now().Add(time.Second), 100, 28); got != "" {
		t.Fatal(got)
	}
}

func TestPlainProgressIsSparseAndEndsWithWork(t *testing.T) {
	var p progressState
	p.update(activity{label: "Reading inventory", stage: true})
	now := time.Now()
	if p.plain(now) != "" {
		t.Fatal("fast work printed")
	}
	first := p.plain(now.Add(3 * time.Second))
	if !strings.Contains(first, "Reading inventory") || strings.Contains(first, "\x1b") {
		t.Fatalf("milestone: %q", first)
	}
	if p.plain(now.Add(4*time.Second)) != "" {
		t.Fatal("duplicate milestone")
	}
	p.update(activity{label: "Reading inventory", status: true})
	if p.plain(now.Add(time.Minute)) != "" {
		t.Fatal("completed work printed")
	}
}
