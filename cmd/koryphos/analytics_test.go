package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/curedbylethe/koryphos/internal/runs"
)

func TestAnalyticsCLIReadOnly(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir, err := runs.Dir("saved")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	ledger := []byte(`{
		"id":"saved","repo":"/private-marker/repo","limit":2,
		"tasks":{"task":{"id":"task","state":"reported",
			"brief":"/private-marker/brief","report":"private-marker report",
			"blocker":"private-marker blocker","terminal":{"id":"private-marker terminal"},
			"config":{"category":"implementation","account":"private-marker account"},
			"attempts":{"1":{"response":{"file":"/private-marker/answer"},
				"evidence":{"producer":{"profile":"worker","harness":"codex"},
					"artifacts":[{"path":"/private-marker/file"}]}}}
		}}
	}`)
	ledgerPath := filepath.Join(dir, "run.json")
	if err := os.WriteFile(ledgerPath, ledger, 0600); err != nil {
		t.Fatal(err)
	}

	var result struct {
		SchemaVersion int    `json:"schema_version"`
		Run           string `json:"run"`
		Execution     struct {
			Missing int             `json:"missing"`
			SumMS   json.RawMessage `json:"sum_ms"`
		} `json:"execution"`
	}
	code, stdout, stderr := invoke(terminalAPI{}, "analytics", "saved")
	if err := json.Unmarshal([]byte(stdout), &result); code != 0 || stderr != "" || err != nil ||
		result.SchemaVersion != 1 || result.Run != "saved" || result.Execution.Missing != 1 ||
		string(result.Execution.SumMS) != "null" || strings.Contains(stdout, "private-marker") {
		t.Fatalf("analytics = (%d, %q, %q), decode: %v", code, stdout, stderr, err)
	}
	code, stdout, stderr = invoke(terminalAPI{}, "analytics", "--help")
	if code != 0 || stderr != "" || !strings.HasPrefix(stdout, "koryphos analytics RUN\n") {
		t.Fatalf("analytics help = (%d, %q, %q)", code, stdout, stderr)
	}
	code, stdout, stderr = invoke(terminalAPI{}, "analytics", "absent")
	if code != 1 || stdout != "" || stderr == "" {
		t.Fatalf("analytics for absent run = (%d, %q, %q)", code, stdout, stderr)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "run.json" {
		t.Fatalf("analytics changed directory entries: %v, %v", entries, err)
	}
	after, err := os.ReadFile(ledgerPath)
	if err != nil || !bytes.Equal(ledger, after) {
		t.Fatalf("analytics changed the ledger: %v", err)
	}
}
