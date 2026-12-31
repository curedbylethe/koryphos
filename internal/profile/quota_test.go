package profile

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestQuotaAntigravity(t *testing.T) {
	const success = `{"status":"SUCCESS","command":{"name":"usage","data":{"account":"private@example.test","groups":[{"name":"Gemini Pro","buckets":[{"id":"daily","window":"24h","remaining_fraction":0.0,"reset_time":"2026-12-31T12:00:00Z"},{"id":"weekly","window":"7d"}]}]}}}`
	longLabel := strings.Repeat("q", 65)
	for _, tc := range []struct {
		name, payload, status, reason string
		script                        string
	}{
		{name: "success", payload: success, status: ok},
		{name: "empty groups", payload: `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[]}}}`, status: ok},
		{name: "fraction above one", payload: strings.Replace(success, "0.0", "1.01", 1), status: unverified, reason: "unrecognized_payload"},
		{name: "fraction below zero", payload: strings.Replace(success, "0.0", "-0.01", 1), status: unverified, reason: "unrecognized_payload"},
		{name: "fraction wrong type", payload: strings.Replace(success, "0.0", `"NaN"`, 1), status: unverified, reason: "unrecognized_payload"},
		{name: "bad reset", payload: strings.Replace(success, "2026-12-31T12:00:00Z", "private timestamp", 1), status: unverified, reason: "unrecognized_payload"},
		{name: "bad bucket", payload: strings.Replace(success, "weekly", "", 1), status: unverified, reason: "unrecognized_payload"},
		{name: "missing buckets", payload: `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini"}]}}}`, status: unverified, reason: "unrecognized_payload"},
		{name: "email in label", payload: strings.Replace(success, "Gemini Pro", "private@example.test", 1), status: unverified, reason: "unrecognized_payload"},
		{name: "path in label", payload: strings.Replace(success, "Gemini Pro", "/tmp/private", 1), status: unverified, reason: "unrecognized_payload"},
		{name: "credential in group", payload: strings.Replace(success, "Gemini Pro", "Bearer example-private-token", 1), status: unverified, reason: "unrecognized_payload"},
		{name: "credential in bucket", payload: strings.Replace(success, "daily", "sk-example-private-token", 1), status: unverified, reason: "unrecognized_payload"},
		{name: "diagnostic in window", payload: strings.Replace(success, "24h", "Error reading quota", 1), status: unverified, reason: "unrecognized_payload"},
		{name: "overlong group", payload: strings.Replace(success, "Gemini Pro", longLabel, 1), status: unverified, reason: "unrecognized_payload"},
		{name: "wrong command", payload: strings.Replace(success, `"usage"`, `"models"`, 1), status: unverified, reason: "unrecognized_payload"},
		{name: "missing groups", payload: `{"status":"SUCCESS","command":{"name":"usage","data":{}}}`, status: unverified, reason: "unrecognized_payload"},
		{name: "malformed JSON", payload: "raw stdout private@example.test", status: unverified, reason: "unrecognized_payload"},
		{name: "API key", payload: `{"status":"ERROR","command":{"name":"usage","error":"API-key auth for private@example.test"}}`, status: "unavailable", reason: "unsupported_auth_or_account"},
		{name: "nonzero exit", payload: success, script: "exit 5", status: unverified, reason: "probe_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, _, project := testConfig(t)
			bin := t.TempDir()
			t.Setenv("PATH", bin)
			writeFile(t, project, "[profiles.default]\nharness = 'antigravity'\nmodel = 'gemini'\n", 0600)
			writeFile(t, filepath.Join(bin, "agy"), `#!/bin/sh
case "$*" in
  'login --status') exit 0 ;;
  '--no-server --output-format json models') printf '%s\n' '{"status":"SUCCESS","command":{"name":"models","data":{"models":[{"id":"gemini"}]}}}' ;;
  '--no-server usage --json')
    printf '%s\n' 'raw stderr private@example.test' >&2
    printf '%s\n' '`+tc.payload+`'
    `+tc.script+`
    ;;
  *) exit 99 ;;
esac
`, 0700)
			result, err := CheckProfile(context.Background(), root, "")
			if err != nil {
				t.Fatal(err)
			}
			assertChecks(t, result, []string{ok, ok, ok, unverified, unverified})
			quota := result.AccountQuota
			if quota == nil || quota.Scope != "account_quota" || quota.Status != tc.status ||
				quota.Reason != tc.reason || quota.Source != "agy usage --json" || quota.Detail == "" {
				t.Fatalf("quota = %+v", quota)
			}
			if tc.name == "success" {
				if len(quota.Groups) != 1 || quota.Groups[0].Name != "Gemini Pro" || len(quota.Groups[0].Buckets) != 2 {
					t.Fatalf("quota groups = %+v", quota.Groups)
				}
				first, second := quota.Groups[0].Buckets[0], quota.Groups[0].Buckets[1]
				if first.ID != "daily" || first.Window != "24h" || first.RemainingFraction == nil ||
					*first.RemainingFraction != 0 || first.ResetTime != "2026-12-31T12:00:00Z" || second.RemainingFraction != nil {
					t.Fatalf("quota buckets = %+v", quota.Groups[0].Buckets)
				}
			} else if len(quota.Groups) != 0 {
				t.Fatalf("unexpected quota groups = %+v", quota.Groups)
			}
			data, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			for _, forbidden := range []string{"private", "raw stdout", "raw stderr", `"usage":`, `"tokens":`, `"cost":`,
				"Bearer", "sk-example", "Error reading quota", longLabel} {
				if strings.Contains(string(data), forbidden) {
					t.Errorf("quota exported %q in %s", forbidden, data)
				}
			}
			if tc.name == "success" && !strings.Contains(string(data), `"remaining_fraction":0`) {
				t.Errorf("explicit zero quota missing: %s", data)
			}
		})
	}
}

func TestQuotaTimeout(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(root, "agy")
	writeFile(t, binary, `#!/bin/sh
[ "$*" = "--no-server usage --json" ] || exit 99
while :; do :; done
`, 0700)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	quota := checkAntigravityQuota(ctx, root, binary)
	if ctx.Err() != context.DeadlineExceeded || quota.Status != unverified || quota.Reason != "probe_failed" ||
		quota.Scope != "account_quota" || quota.Source != "agy usage --json" || len(quota.Groups) != 0 {
		t.Fatalf("timeout quota = %+v, context error = %v", quota, ctx.Err())
	}
}

func TestQuotaOtherHarnesses(t *testing.T) {
	for _, harness := range []string{"codex", "claude", "opencode", "opencode-native"} {
		t.Run(harness, func(t *testing.T) {
			root, _, project := testConfig(t)
			bin := t.TempDir()
			t.Setenv("PATH", bin)
			writeFile(t, project, "[profiles.default]\nharness = '"+harness+"'\n", 0600)
			sentinel := filepath.Join(root, "unexpected")
			writeFile(t, filepath.Join(bin, harness), `#!/bin/sh
case "$*" in
  'login status') exit 0 ;;
  'auth status') printf '%s\n' '{"loggedIn":true}' ;;
  'auth list') printf '%s\n' '1 stored' ;;
  *) : > unexpected; exit 99 ;;
esac
`, 0700)
			result, err := CheckProfile(context.Background(), root, "")
			if err != nil {
				t.Fatal(err)
			}
			assertChecks(t, result, []string{ok, ok, unverified, unverified, unverified})
			quota := result.AccountQuota
			if quota == nil || quota.Scope != "account_quota" || quota.Status != "unavailable" ||
				quota.Reason != "no_native_noninteractive_quota_probe" || quota.Source != "" || len(quota.Groups) != 0 {
				t.Fatalf("quota = %+v", quota)
			}
			if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
				t.Fatalf("unexpected command sentinel: %v", err)
			}
		})
	}
}
