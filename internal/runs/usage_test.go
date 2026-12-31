package runs

import (
	"encoding/json"
	"math"
	"slices"
	"testing"
)

var testUsageBinding = UsageBinding{Run: "run", Task: "task", Attempt: 2, LaunchID: "launch2", Harness: "codex", Account: "work"}

func usageReceipt(id string) UsageReceipt {
	binding := testUsageBinding
	return UsageReceipt{Run: binding.Run, Task: binding.Task, Attempt: binding.Attempt, LaunchID: binding.LaunchID,
		Harness: binding.Harness, Account: &binding.Account, Scope: "attempt", Source: "harness",
		ReceiptID: id, CacheSemantic: "unknown", ReasoningSemantic: "unknown", Coverage: "complete"}
}

func usageValue[T any](value T) *T { return &value }

func TestUsageRejectsInvalidReceipts(t *testing.T) {
	for name, change := range map[string]func(*UsageReceipt){
		"missing run":          func(r *UsageReceipt) { r.Run = "" },
		"missing task":         func(r *UsageReceipt) { r.Task = "" },
		"zero attempt":         func(r *UsageReceipt) { r.Attempt = 0 },
		"missing source":       func(r *UsageReceipt) { r.Source = " " },
		"missing launch":       func(r *UsageReceipt) { r.LaunchID = "" },
		"missing scope":        func(r *UsageReceipt) { r.Scope = "" },
		"missing harness":      func(r *UsageReceipt) { r.Harness = "" },
		"missing ID":           func(r *UsageReceipt) { r.ReceiptID = "" },
		"wrong run":            func(r *UsageReceipt) { r.Run = "other" },
		"wrong task":           func(r *UsageReceipt) { r.Task = "other" },
		"wrong harness":        func(r *UsageReceipt) { r.Harness = "claude" },
		"late attempt":         func(r *UsageReceipt) { r.Attempt-- },
		"old launch":           func(r *UsageReceipt) { r.LaunchID = "launch1" },
		"cross-account ID":     func(r *UsageReceipt) { r.Account = usageValue("other") },
		"session scope":        func(r *UsageReceipt) { r.Scope = "session" },
		"account scope":        func(r *UsageReceipt) { r.Scope = "account" },
		"quota scope":          func(r *UsageReceipt) { r.Scope = "account_quota" },
		"cache semantics":      func(r *UsageReceipt) { r.CacheSemantic = "guess" },
		"reasoning semantics":  func(r *UsageReceipt) { r.ReasoningSemantic = "guess" },
		"coverage":             func(r *UsageReceipt) { r.Coverage = "" },
		"negative input":       func(r *UsageReceipt) { r.InputTokens = usageValue(int64(-1)) },
		"negative cached":      func(r *UsageReceipt) { r.CachedInputTokens = usageValue(int64(-1)) },
		"negative cache write": func(r *UsageReceipt) { r.CacheWriteTokens = usageValue(int64(-1)) },
		"negative output":      func(r *UsageReceipt) { r.OutputTokens = usageValue(int64(-1)) },
		"negative reasoning":   func(r *UsageReceipt) { r.ReasoningTokens = usageValue(int64(-1)) },
		"synthetic zero":       func(r *UsageReceipt) { r.SyntheticZero = true; r.InputTokens = usageValue(int64(0)) },
		"missing generation":   func(r *UsageReceipt) { r.Cumulative.Generation = "" },
		"missing baseline":     func(r *UsageReceipt) { r.Cumulative.Baseline = nil },
		"negative baseline":    func(r *UsageReceipt) { r.Cumulative.Baseline = usageValue(int64(-1)) },
		"negative value":       func(r *UsageReceipt) { r.Cumulative.Value = usageValue(int64(-1)) },
		"negative previous":    func(r *UsageReceipt) { r.Cumulative.Previous = usageValue(int64(-1)) },
		"previous before base": func(r *UsageReceipt) { r.Cumulative.Previous = usageValue(int64(9)) },
		"counter reset":        func(r *UsageReceipt) { r.Cumulative.Value = usageValue(int64(9)) },
		"counter regression":   func(r *UsageReceipt) { r.Cumulative.Previous = usageValue(int64(12)) },
		"invalid cost basis":   func(r *UsageReceipt) { r.Cost.Basis = "" },
		"NaN cost":             func(r *UsageReceipt) { r.Cost.Amount = usageValue(math.NaN()) },
		"infinite cost":        func(r *UsageReceipt) { r.Cost.Amount = usageValue(math.Inf(1)) },
		"negative cost":        func(r *UsageReceipt) { r.Cost.Amount = usageValue(-1.0) },
		"missing currency":     func(r *UsageReceipt) { r.Cost.Currency = " " },
	} {
		t.Run(name, func(t *testing.T) {
			first := usageReceipt("same")
			receipt := first
			receipt.Cumulative = &CumulativeCounter{Generation: "generation", Baseline: usageValue(int64(10)), Value: usageValue(int64(11))}
			receipt.Cost = &UsageCost{Basis: "provider_reported", Currency: "USD", Amount: usageValue(1.0)}
			change(&receipt)
			if err := ValidateUsageReceipt(testUsageBinding, receipt); err == nil {
				t.Fatal("invalid receipt accepted")
			}
			if _, err := AggregateUsageReceipts(testUsageBinding, []UsageReceipt{first, receipt}); err == nil {
				t.Fatal("invalid receipt accepted as a replay")
			}
		})
	}
}

func TestUsageSubsetCounts(t *testing.T) {
	for _, tc := range []struct {
		cache, reasoning string
		reject           bool
	}{
		{"subset_of_input", "unknown", true},
		{"disjoint_from_input", "unknown", false},
		{"unknown", "subset_of_output", true},
		{"unknown", "disjoint_from_output", false},
	} {
		t.Run(tc.cache+"-"+tc.reasoning, func(t *testing.T) {
			receipt := usageReceipt("tokens")
			receipt.CacheSemantic, receipt.ReasoningSemantic = tc.cache, tc.reasoning
			receipt.CachedInputTokens, receipt.ReasoningTokens = usageValue(int64(1)), usageValue(int64(1))
			if err := ValidateUsageReceipt(testUsageBinding, receipt); err != nil {
				t.Fatalf("missing totals: %v", err)
			}
			receipt.InputTokens, receipt.OutputTokens = usageValue(int64(0)), usageValue(int64(0))
			if err := ValidateUsageReceipt(testUsageBinding, receipt); (err != nil) != tc.reject {
				t.Fatalf("validation = %v, want rejection %t", err, tc.reject)
			}
		})
	}
}

func TestUsageRequiredWireFields(t *testing.T) {
	const base = `{"run":"run","task":"task","attempt":2,"launch_id":"launch2","harness":"codex","scope":"attempt","source":"harness","receipt_id":"wire","cache_semantic":"unknown","reasoning_semantic":"unknown","coverage":"complete"`
	const counter = `,"cumulative":{"generation":"a","baseline":0`
	for _, tc := range []struct {
		name, fields, account string
		valid, zero           bool
	}{
		{name: "omitted account"},
		{name: "null account", fields: `,"account":null`},
		{name: "whitespace account", fields: `,"account":"  "`},
		{name: "whitespace binding", fields: `,"account":"  "`, account: "  "},
		{name: "untrimmed alias", fields: `,"account":"work "`, account: "work "},
		{name: "explicit empty account", fields: `,"account":""`, valid: true},
		{name: "explicit alias", fields: `,"account":"work"`, account: "work", valid: true},
		{name: "omitted value", fields: `,"account":""` + counter + `}`},
		{name: "null value", fields: `,"account":""` + counter + `,"value":null}`},
		{name: "explicit zero value", fields: `,"account":""` + counter + `,"value":0}`, valid: true, zero: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var receipt UsageReceipt
			if err := json.Unmarshal([]byte(base+tc.fields+`}`), &receipt); err != nil {
				t.Fatal(err)
			}
			binding := testUsageBinding
			binding.Account = tc.account
			got, err := AggregateUsageReceipts(binding, []UsageReceipt{receipt})
			if (err == nil) != tc.valid {
				t.Fatalf("valid = %t, got error %v", tc.valid, err)
			}
			if tc.zero && (got.CumulativeDelta == nil || *got.CumulativeDelta != 0) {
				t.Fatalf("expected cumulative delta of zero, got %+v", got)
			}
		})
	}
}

func TestUsageMissingZeroAndReplay(t *testing.T) {
	missing := usageSummary(t, nil)
	if missing.Coverage != "unknown" || missing.InputTokens != nil || missing.CachedInputTokens != nil ||
		missing.CostStatus != "unavailable" || missing.BilledCost != nil {
		t.Fatalf("missing usage = %+v", missing)
	}
	first, second := usageReceipt("step1"), usageReceipt("step2")
	first.InputTokens, first.CachedInputTokens, first.Model = usageValue(int64(2)), usageValue(int64(0)), "z"
	second.InputTokens, second.Coverage, second.Model = usageValue(int64(3)), "partial", "a"
	replay := usageReceipt("step1")
	replay.InputTokens, replay.CachedInputTokens, replay.Model = usageValue(int64(2)), usageValue(int64(0)), "z"
	summary := usageSummary(t, []UsageReceipt{first, second, replay})
	if summary.InputTokens == nil || *summary.InputTokens != 5 || summary.CachedInputTokens == nil ||
		*summary.CachedInputTokens != 0 || !summary.CacheTotalsAvailable || summary.OutputTokens != nil ||
		summary.CacheWriteTokens != nil || summary.Coverage != "partial" || !slices.Equal(summary.Models, []string{"a", "z"}) {
		t.Fatalf("aggregate = %+v", summary)
	}
	second.Coverage = "unknown"
	if summary := usageSummary(t, []UsageReceipt{first, second}); summary.Coverage != "partial" {
		t.Fatalf("partial count coverage = %q", summary.Coverage)
	}
	second.CachedInputTokens = usageValue(int64(0))
	if summary := usageSummary(t, []UsageReceipt{first, second}); summary.Coverage != "unknown" {
		t.Fatalf("mixed coverage = %q", summary.Coverage)
	}
	replay.CachedInputTokens = nil
	if _, err := AggregateUsageReceipts(testUsageBinding, []UsageReceipt{first, replay}); err == nil {
		t.Fatal("missing count accepted as replay of explicit zero")
	}
	evidence, err := json.Marshal(AttemptEvidence{})
	if err != nil || string(evidence) != "{}" {
		t.Fatalf("legacy evidence = %s (%v)", evidence, err)
	}
	evidence, err = json.Marshal(AttemptEvidence{Usage: &first})
	var decoded AttemptEvidence
	if err != nil || json.Unmarshal(evidence, &decoded) != nil || decoded.Usage == nil ||
		decoded.Usage.CachedInputTokens == nil || *decoded.Usage.CachedInputTokens != 0 || decoded.Usage.OutputTokens != nil {
		t.Fatalf("usage evidence = %s (%v)", evidence, err)
	}
}

func TestUsageCumulativeHighWater(t *testing.T) {
	first, second := usageReceipt("first"), usageReceipt("second")
	first.Cumulative = &CumulativeCounter{Generation: "a", Baseline: usageValue(int64(10)), Value: usageValue(int64(15))}
	second.Cumulative = &CumulativeCounter{Generation: "a", Baseline: usageValue(int64(10)), Value: usageValue(int64(20)), Previous: usageValue(int64(15))}
	summary := usageSummary(t, []UsageReceipt{first, second, first})
	if summary.CumulativeDelta == nil || *summary.CumulativeDelta != 10 || summary.Coverage != "complete" || summary.InputTokens != nil {
		t.Fatalf("cumulative usage = %+v", summary)
	}
	for name, counter := range map[string]CumulativeCounter{
		"generation change": {"b", usageValue(int64(10)), usageValue(int64(20)), nil},
		"changed baseline":  {"a", usageValue(int64(11)), usageValue(int64(20)), nil},
		"out of order":      {"a", usageValue(int64(10)), usageValue(int64(14)), nil},
		"stale previous":    {"a", usageValue(int64(10)), usageValue(int64(20)), usageValue(int64(14))},
		"jumped previous":   {"a", usageValue(int64(10)), usageValue(int64(20)), usageValue(int64(16))},
	} {
		t.Run(name, func(t *testing.T) {
			second.Cumulative = &counter
			if _, err := AggregateUsageReceipts(testUsageBinding, []UsageReceipt{first, second}); err == nil {
				t.Fatal("inconsistent counter series accepted")
			}
		})
	}
}

func TestUsagePartialReceiptFields(t *testing.T) {
	first, second := usageReceipt("first"), usageReceipt("second")
	first.InputTokens = usageValue(int64(2))
	first.Cost = &UsageCost{Amount: usageValue(1.0), Currency: "USD", Basis: "provider_reported"}
	got := usageSummary(t, []UsageReceipt{first, second, first})
	if got.Coverage != "partial" || got.InputTokens == nil || *got.InputTokens != 2 ||
		got.BilledCost != nil || got.CostStatus != "unavailable" {
		t.Fatalf("partial receipt fields = %+v", got)
	}
}

func TestUsageMixedTokenSemantics(t *testing.T) {
	first, second := usageReceipt("first"), usageReceipt("second")
	first.CacheSemantic, first.ReasoningSemantic = "subset_of_input", "subset_of_output"
	first.CachedInputTokens, first.CacheWriteTokens, first.ReasoningTokens = usageValue(int64(2)), usageValue(int64(3)), usageValue(int64(4))
	second.CacheSemantic, second.ReasoningSemantic = "disjoint_from_input", "disjoint_from_output"
	for _, receipt := range []UsageReceipt{second, usageReceipt("unknown")} {
		got := usageSummary(t, []UsageReceipt{first, receipt})
		if got.CacheSemantic != "mixed" || got.ReasoningSemantic != "mixed" || got.CacheTotalsAvailable ||
			got.ReasoningTotalsAvailable || got.CachedInputTokens != nil || got.CacheWriteTokens != nil || got.ReasoningTokens != nil {
			t.Fatalf("mixed semantics = %+v", got)
		}
	}
	got := usageSummary(t, []UsageReceipt{first})
	if !got.CacheTotalsAvailable || !got.ReasoningTotalsAvailable || got.CacheSemantic != "subset_of_input" ||
		got.ReasoningSemantic != "subset_of_output" || *got.CacheWriteTokens != 3 || *got.ReasoningTokens != 4 {
		t.Fatalf("uniform semantics = %+v", got)
	}
}

func TestUsageCostGating(t *testing.T) {
	reported := UsageCost{Amount: usageValue(1.25), Currency: "USD", Basis: "provider_reported"}
	estimate := UsageCost{Amount: usageValue(5.0), Currency: "USD", Basis: "estimate"}
	euro := UsageCost{Amount: usageValue(1.0), Currency: "EUR", Basis: "provider_reported"}
	for _, tc := range []struct {
		costs []UsageCost
		want  string
	}{
		{[]UsageCost{reported, reported}, "provider_reported"},
		{[]UsageCost{estimate}, "estimate_only"},
		{[]UsageCost{reported, estimate}, "mixed_basis"},
		{[]UsageCost{reported, euro}, "mixed_currency"},
		{[]UsageCost{{Basis: "unknown", Currency: "USD", Amount: usageValue(1.0)}}, "unavailable"},
		{[]UsageCost{reported, {Basis: "provider_reported", Currency: "USD"}}, "unavailable"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			var receipts []UsageReceipt
			for i, cost := range tc.costs {
				receipt := usageReceipt(string(rune('a' + i)))
				receipt.Cost = &cost
				receipts = append(receipts, receipt)
			}
			got := usageSummary(t, receipts)
			if got.CostStatus != tc.want {
				t.Fatalf("cost status = %q, want %q", got.CostStatus, tc.want)
			}
			if tc.want == "provider_reported" {
				if got.BilledCost == nil || got.BilledCost.Amount == nil || *got.BilledCost.Amount != 2.5 ||
					got.BilledCost.Currency != "USD" || got.BilledCost.Basis != "provider_reported" {
					t.Fatalf("billed cost = %+v", got.BilledCost)
				}
			} else if got.BilledCost != nil {
				t.Fatalf("unattributed billed cost = %+v", got.BilledCost)
			}
		})
	}
}

func TestUsageRejectsTotalOverflow(t *testing.T) {
	first, second := usageReceipt("first"), usageReceipt("second")
	first.InputTokens, second.InputTokens = usageValue(int64(math.MaxInt64)), usageValue(int64(1))
	if _, err := AggregateUsageReceipts(testUsageBinding, []UsageReceipt{first, second}); err == nil {
		t.Fatal("overflowing token total accepted")
	}
	first.InputTokens, second.InputTokens = nil, nil
	cost := UsageCost{Amount: usageValue(math.MaxFloat64), Currency: "USD", Basis: "provider_reported"}
	first.Cost, second.Cost = &cost, &cost
	if _, err := AggregateUsageReceipts(testUsageBinding, []UsageReceipt{first, second}); err == nil {
		t.Fatal("overflowing billed total accepted")
	}
}

func usageSummary(t *testing.T, receipts []UsageReceipt) UsageSummary {
	t.Helper()
	got, err := AggregateUsageReceipts(testUsageBinding, receipts)
	if err != nil {
		t.Fatal(err)
	}
	return got
}
