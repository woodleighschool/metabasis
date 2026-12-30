//go:build postgres

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/woodleighschool/metabasis/internal/config"
	"github.com/woodleighschool/metabasis/internal/intent"
	"github.com/woodleighschool/metabasis/internal/store"
	"github.com/woodleighschool/metabasis/internal/testutil/testdb"
)

func TestInspectAndDeleteUnprocessedIntent(t *testing.T) {
	t.Parallel()
	databaseURL := testdb.Create(t, testDatabaseURL(t))
	configPath := writeCommandConfig(t, t.TempDir(), "config.yaml", fmt.Sprintf(`version: 2
connections:
  microsoft:
    type: microsoft_graph
    tenant_id: tenant
    client_id: client
    client_secret: secret
database:
  url: %s
webhooks:
  freshservice:
    path: /webhooks/freshservice
    bearer_token: token
identity:
  connection: microsoft
  groups:
    students: [student-group]
    overseas_access: [overseas-access]
rules:
  - name: students
    when: '"students" in user.groups'
    states:
      active:
        present: [overseas_access]
`, databaseURL))
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}
	intentStore, err := store.Open(t.Context(), cfg.Database, true)
	if err != nil {
		t.Fatalf("store.Open() error = %v", err)
	}
	settlements, _ := newRootCommand()
	settlements.SetArgs([]string{"settlements", "--config", configPath, "--json"})
	var output bytes.Buffer
	settlements.SetOut(&output)
	if err := settlements.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	var report struct {
		Settlements []store.ManualSettlement
	}
	if err := json.Unmarshal(output.Bytes(), &report); err != nil || report.Settlements == nil || len(report.Settlements) != 0 {
		t.Fatalf("empty settlements = %s, err %v", output.String(), err)
	}
	emptyCommand, _ := newRootCommand()
	emptyCommand.SetArgs([]string{"intents", "list", "--config", configPath, "--json"})
	var emptyOutput bytes.Buffer
	emptyCommand.SetOut(&emptyOutput)
	if err := emptyCommand.Execute(); err != nil {
		t.Fatal(err)
	}
	var emptyReport struct {
		Intents []intent.Intent `json:"intents"`
	}
	if err := json.Unmarshal(emptyOutput.Bytes(), &emptyReport); err != nil {
		t.Fatal(err)
	}
	if emptyReport.Intents == nil || len(emptyReport.Intents) != 0 {
		t.Fatalf("empty report = %s", emptyOutput.String())
	}
	now := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	if err := intentStore.UpsertIntent(t.Context(), intent.Intent{
		Source: "freshservice", ID: "SR-1", Subject: "student@example.com",
		StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour),
	}, now); err != nil {
		t.Fatalf("UpsertIntent() error = %v", err)
	}
	intentStore.Close()

	listCommand, _ := newRootCommand()
	listCommand.SetArgs([]string{"intents", "list", "--config", configPath})
	var listOutput bytes.Buffer
	listCommand.SetOut(&listOutput)
	if err := listCommand.Execute(); err != nil {
		t.Fatalf("intents list error = %v", err)
	}
	if output := listOutput.String(); !strings.Contains(output, "freshservice") || !strings.Contains(output, "SR-1") {
		t.Errorf("intents list output = %q", output)
	}

	showCommand, _ := newRootCommand()
	showCommand.SetArgs([]string{"intents", "show", "freshservice", "SR-1", "--json", "--config", configPath})
	var showOutput bytes.Buffer
	showCommand.SetOut(&showOutput)
	if err := showCommand.Execute(); err != nil {
		t.Fatalf("intents show error = %v", err)
	}
	if output := showOutput.String(); !strings.Contains(output, `"source":"freshservice"`) ||
		!strings.Contains(output, `"subject":"student@example.com"`) {
		t.Errorf("intents show output = %q", output)
	}
	for _, dryRun := range []bool{true, false} {
		command, _ := newRootCommand()
		args := []string{"intents", "delete", "freshservice", "SR-1", "--config", configPath, "--json"}
		if dryRun {
			args = append(args, "--dry-run")
		}
		command.SetArgs(args)
		var output bytes.Buffer
		command.SetOut(&output)
		if err := command.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		var report deleteReport
		if err := json.Unmarshal(output.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		if report.Deleted == dryRun || report.ID != "SR-1" || (dryRun && (report.Plan == nil || report.Plan.State != "")) ||
			(!dryRun && (report.Result == nil || report.Result.Subject != "student@example.com")) {
			t.Fatalf("delete report = %s", output.String())
		}
	}
	store, err := store.Open(t.Context(), cfg.Database, false)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if intents, err := store.ListAllIntents(t.Context()); err != nil || len(intents) != 0 {
		t.Fatalf("remaining intents = %v, error = %v", intents, err)
	}
	if _, err := store.GetIntent(t.Context(), "freshservice", "SR-1"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("deleted intent lookup = %v", err)
	}
}

func testDatabaseURL(t *testing.T) string {
	t.Helper()
	value := os.Getenv("METABASIS_TEST_DATABASE_URL")
	if value == "" {
		t.Fatal("METABASIS_TEST_DATABASE_URL is required for PostgreSQL tests")
	}
	return value
}
