package main

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/fatih/color"

	"github.com/woodleighschool/metabasis/internal/intent"
	"github.com/woodleighschool/metabasis/internal/planner"
	"github.com/woodleighschool/metabasis/internal/reconcile"
	"github.com/woodleighschool/metabasis/internal/store"
)

type planReport struct {
	Plan  *planner.Plan `json:"plan,omitempty"`
	Error string        `json:"error,omitempty"`
}

type applyTotals struct {
	Subjects  int `json:"subjects"`
	Applied   int `json:"applied"`
	Unchanged int `json:"unchanged"`
	Skipped   int `json:"skipped"`
	Failed    int `json:"failed"`
	Added     int `json:"added"`
	Removed   int `json:"removed"`
}

type applyReport struct {
	Subjects []reconcile.Result `json:"subjects"`
	Totals   applyTotals        `json:"totals"`
	Error    string             `json:"error,omitempty"`
}

func writePlan(writer io.Writer, jsonOutput bool, event intent.Intent, plan planner.Plan, planErr error) error {
	if planErr != nil {
		if jsonOutput {
			return writeJSON(writer, planReport{Error: planErr.Error()})
		}
		return nil
	}
	if jsonOutput {
		return writeJSON(writer, planReport{Plan: &plan})
	}
	return writePlanText(writer, "event preview", event, plan)
}

type deleteReport struct {
	Source  string            `json:"source"`
	ID      string            `json:"id"`
	Deleted bool              `json:"deleted"`
	Plan    *planner.Plan     `json:"plan,omitempty"`
	Result  *reconcile.Result `json:"result,omitempty"`
}

func writeDeletion(writer io.Writer, jsonOutput bool, report deleteReport) error {
	if jsonOutput {
		return writeJSON(writer, report)
	}
	name := reportText(report.Source) + "/" + reportText(report.ID)
	if report.Plan != nil {
		return writePlanText(writer, "would delete "+name, intent.Intent{}, *report.Plan)
	}
	style := newTextStyle(writer)
	_, err := fmt.Fprintf(writer, "%s Deleted %s\n%s", style.paint("✓", color.FgHiGreen), name, renderSubject(style, *report.Result))
	return err
}

func writePlanText(writer io.Writer, title string, event intent.Intent, plan planner.Plan) error {
	style := newTextStyle(writer)
	var text strings.Builder
	fmt.Fprintf(&text, "%s %s\n", style.result("→", color.FgHiYellow, reportText(plan.Subject)), title)
	if plan.User.UserPrincipalName != "" && plan.User.UserPrincipalName != plan.Subject {
		fmt.Fprintln(&text, "  "+style.label("Resolved"), reportText(plan.User.UserPrincipalName))
	}
	if plan.User.Disabled {
		text.WriteString("  Entra account disabled\n")
	}
	if plan.Rule != "" {
		fmt.Fprintln(&text, "  "+style.label("Rule"), reportText(plan.Rule))
	}
	if plan.State != "" {
		fmt.Fprintln(&text, "  "+style.label("State"), plan.State)
	}
	for _, accepted := range plan.Intents {
		label := "Intent"
		if accepted.Source == strings.TrimSpace(event.Source) && accepted.ID == strings.TrimSpace(event.ID) {
			label = "Event"
		}
		fmt.Fprintf(&text, "  %s %s/%s (%s)\n", style.label(label), reportText(accepted.Source), reportText(accepted.ID), accepted.Phase)
	}
	switch {
	case plan.State == "":
		text.WriteString("  No membership changes\n")
	case len(plan.PresentGroups)+len(plan.AbsentGroups) == 0:
		fmt.Fprintf(&text, "  %s\n", noChangeReason(plan))
	default:
		fmt.Fprintln(&text, "  "+style.label("Memberships"))
		for _, group := range plan.PresentGroups {
			state := "already present"
			if slices.Contains(plan.AddGroups, group) {
				state = style.paint("absent", color.Faint) + " → " + style.paint("present", color.FgHiGreen)
			}
			fmt.Fprintln(&text, "    "+style.label(reportText(group)), state)
		}
		for _, group := range plan.AbsentGroups {
			state := "already absent"
			if slices.Contains(plan.RemoveGroups, group) {
				state = style.paint("present", color.Faint) + " → " + style.paint("absent", color.FgRed)
			}
			fmt.Fprintln(&text, "    "+style.label(reportText(group)), state)
		}
	}
	var preserved []string
	for _, group := range plan.CurrentGroups {
		if !slices.Contains(plan.PresentGroups, group) && !slices.Contains(plan.AbsentGroups, group) {
			preserved = append(preserved, reportText(group))
		}
	}
	if len(preserved) > 0 {
		fmt.Fprintln(&text, "  "+style.label("Preserved"), strings.Join(preserved, ", "))
	}
	if plan.NextTransition != nil {
		fmt.Fprintln(&text, "  "+style.label("Next transition"), plan.NextTransition.Format(time.RFC3339))
	}
	_, err := io.WriteString(writer, text.String())
	return err
}

func noChangeReason(plan planner.Plan) string {
	switch {
	case plan.SkipReason != "":
		return reportText(plan.SkipReason)
	case len(plan.Intents) == 0 && plan.State == "":
		return "no accepted intents"
	case plan.Rule == "":
		return "no matching rule"
	case len(plan.PresentGroups)+len(plan.AbsentGroups) == 0:
		return "no assertions for this state"
	default:
		return "all membership assertions satisfied"
	}
}

func writeSettlements(writer io.Writer, jsonOutput bool, rows []store.ManualSettlement) error {
	if jsonOutput {
		return writeJSON(writer, map[string]any{"settlements": rows})
	}
	if len(rows) == 0 {
		_, err := fmt.Fprintln(writer, "No accounts awaiting manual cleanup.")
		return err
	}
	table := tabwriter.NewWriter(writer, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(table, "SUBJECT\tENTRA OBJECT ID\tUPDATED"); err != nil {
		return err
	}
	for _, row := range rows {
		if _, err := fmt.Fprintf(table, "%s\t%s\t%s\n", reportText(row.Subject), reportText(row.ManagedIdentity), row.UpdatedAt.Format(time.RFC3339)); err != nil {
			return err
		}
	}
	return table.Flush()
}

func writeIntents(writer io.Writer, jsonOutput bool, intents []intent.Intent, now time.Time) error {
	if jsonOutput {
		type listedIntent struct {
			intent.Intent
			Phase intent.Phase `json:"phase"`
		}
		rows := make([]listedIntent, 0, len(intents))
		for _, accepted := range intents {
			rows = append(rows, listedIntent{Intent: accepted, Phase: accepted.PhaseAt(now)})
		}
		return writeJSON(writer, map[string]any{"intents": rows})
	}
	if len(intents) == 0 {
		_, err := fmt.Fprintln(writer, "No accepted intents.")
		return err
	}
	table := tabwriter.NewWriter(writer, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(table, "SOURCE\tID\tSUBJECT\tPHASE\tSTARTS\tENDS"); err != nil {
		return err
	}
	for _, accepted := range intents {
		if _, err := fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\n",
			reportText(accepted.Source), reportText(accepted.ID), reportText(accepted.Subject), accepted.PhaseAt(now),
			accepted.StartsAt.Format(time.RFC3339), accepted.EndsAt.Format(time.RFC3339)); err != nil {
			return err
		}
	}
	if err := table.Flush(); err != nil {
		return err
	}
	_, err := fmt.Fprintf(writer, "\n%s %d\n", newTextStyle(writer).title("Intents"), len(intents))
	return err
}

// writeApplyReport ends an apply: the JSON document, or the totals below the
// subjects that streamed as they finished.
func writeApplyReport(writer io.Writer, jsonOutput bool, results []reconcile.Result, runErr error) error {
	if results == nil {
		results = []reconcile.Result{}
	}
	report := applyReport{Subjects: results}
	totals := &report.Totals
	totals.Subjects = len(results)
	for _, result := range results {
		totals.Added += len(result.AddedGroups)
		totals.Removed += len(result.RemovedGroups)
		switch subjectStatus(result) {
		case "failed":
			totals.Failed++
		case "applied":
			totals.Applied++
		case "skipped":
			totals.Skipped++
		default:
			totals.Unchanged++
		}
	}
	if runErr != nil {
		report.Error = runErr.Error()
	}
	if jsonOutput {
		return writeJSON(writer, report)
	}
	style := newTextStyle(writer)
	var text strings.Builder
	if totals.Applied+totals.Failed+totals.Skipped > 0 {
		text.WriteByte('\n')
	}
	title := "Apply"
	if runErr != nil {
		title += " incomplete"
	}
	noun := "subjects"
	if totals.Subjects == 1 {
		noun = "subject"
	}
	fmt.Fprintf(&text, "%s %d %s", style.title(title), totals.Subjects, noun)
	for _, count := range []struct {
		n     int
		label string
	}{
		{totals.Applied, "applied"}, {totals.Unchanged, "unchanged"}, {totals.Skipped, "skipped"}, {totals.Failed, "failed"},
	} {
		if count.n > 0 {
			fmt.Fprintf(&text, ", %d %s", count.n, count.label)
		}
	}
	text.WriteByte('\n')
	if totals.Added+totals.Removed > 0 {
		fmt.Fprintf(&text, "%s %d added, %d removed\n", style.title("Memberships"), totals.Added, totals.Removed)
	}
	_, err := io.WriteString(writer, text.String())
	return err
}

func subjectStatus(result reconcile.Result) string {
	switch {
	case result.Error != "" || result.FailedOperation != nil:
		return "failed"
	case result.Plan != nil && result.Plan.SkipReason != "":
		return "skipped"
	case len(result.AddedGroups)+len(result.RemovedGroups) > 0:
		return "applied"
	}
	return "unchanged"
}

func renderSubject(style textStyle, result reconcile.Result) string {
	var text strings.Builder
	mark, attribute := "✓", color.FgHiGreen
	status := subjectStatus(result)
	switch status {
	case "failed":
		mark, attribute = "✗", color.FgHiRed
	case "skipped":
		mark, attribute = "–", color.FgHiYellow
	}
	text.WriteString(style.result(mark, attribute, reportText(result.Subject)))
	if status == "unchanged" || status == "skipped" {
		text.WriteString(" " + status)
		if result.Plan != nil {
			fmt.Fprintf(&text, " (%s)", noChangeReason(*result.Plan))
		}
	}
	if result.Plan != nil && result.Plan.User.Disabled {
		text.WriteString(" disabled account, settled policy")
	}
	text.WriteByte('\n')
	for _, group := range result.AddedGroups {
		fmt.Fprintf(&text, "  %s\n", style.paint("+ "+reportText(group), color.FgGreen))
	}
	for _, group := range result.RemovedGroups {
		fmt.Fprintf(&text, "  %s\n", style.paint("- "+reportText(group), color.FgRed))
	}
	if result.Error != "" {
		fmt.Fprintf(&text, "  %s\n", style.paint(reportText(result.Error), color.FgHiRed))
	} else if failed := result.FailedOperation; failed != nil {
		fmt.Fprintln(&text, "  "+style.paint("Failed:", color.FgHiRed), reportText(failed.Action), reportText(failed.Group))
	}
	if result.Plan != nil && status == "failed" {
		writeOutstanding(&text, style, "add", result.Plan.AddGroups, result.AddedGroups, result.FailedOperation)
		writeOutstanding(&text, style, "remove", result.Plan.RemoveGroups, result.RemovedGroups, result.FailedOperation)
	}
	return text.String()
}

func writeOutstanding(text *strings.Builder, style textStyle, action string, planned, completed []string, failed *reconcile.MembershipOperation) {
	for _, group := range planned {
		if slices.Contains(completed, group) || failed != nil && failed.Action == action && failed.Group == group {
			continue
		}
		fmt.Fprintln(text, "  "+style.label("Not attempted"), action, reportText(group))
	}
}

func writeJSON(writer io.Writer, value any) error {
	encoder := json.NewEncoder(writer)
	encoder.SetEscapeHTML(false)
	return encoder.Encode(value)
}

func writeIntent(writer io.Writer, jsonOutput bool, accepted intent.Intent, state store.State, now time.Time) error {
	if jsonOutput {
		return writeJSON(writer, map[string]any{
			"intent": accepted,
			"phase":  accepted.PhaseAt(now),
			"state":  state,
		})
	}
	style := newTextStyle(writer)
	var text strings.Builder
	fmt.Fprintf(&text, "%s %s\n", style.title(reportText(accepted.Source+"/"+accepted.ID)), accepted.PhaseAt(now))
	fmt.Fprintln(&text, "  "+style.label("Subject"), reportText(accepted.Subject))
	fmt.Fprintln(&text, "  "+style.label("Starts"), accepted.StartsAt.Format(time.RFC3339))
	fmt.Fprintln(&text, "  "+style.label("Ends"), accepted.EndsAt.Format(time.RFC3339))
	fmt.Fprintln(&text, "  "+style.label("Updated"), accepted.UpdatedAt.Format(time.RFC3339))
	for _, field := range []struct {
		name  string
		value *time.Time
	}{
		{"Last attempt", state.LastAttemptAt}, {"Last success", state.LastSuccessAt},
		{"Next intent boundary", state.NextTransitionAt}, {"Next retry", state.NextRetryAt},
	} {
		if field.value != nil {
			fmt.Fprintln(&text, "  "+style.label(field.name), field.value.Format(time.RFC3339))
		}
	}
	if state.LastAttemptAt == nil {
		fmt.Fprintln(&text, "  "+style.label("Last attempt"), "none")
	}
	if state.RetryCount != 0 {
		fmt.Fprintln(&text, "  "+style.label("Retry count"), state.RetryCount)
	}
	if state.LastError != "" {
		fmt.Fprintf(&text, "  %s %s\n", style.paint("✗ Last error:", color.FgHiRed), reportText(state.LastError))
	}
	_, err := io.WriteString(writer, text.String())
	return err
}

// reportText escapes characters that could change the report layout or
// control the terminal, and keeps printable text as it is.
func reportText(value string) string {
	var text strings.Builder
	for _, r := range value {
		if strconv.IsPrint(r) {
			text.WriteRune(r)
		} else {
			quoted := strconv.QuoteRune(r)
			text.WriteString(quoted[1 : len(quoted)-1])
		}
	}
	return text.String()
}
