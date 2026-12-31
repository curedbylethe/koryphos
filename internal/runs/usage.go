package runs

import (
	"errors"
	"math"
	"reflect"
	"slices"
	"strings"
)

// UsageBinding identifies the attempt and launch that may supply usage.
// An empty account alias must match an explicit empty receipt alias.
type UsageBinding struct {
	Run      string
	Task     string
	Attempt  int
	Harness  string
	Account  string
	LaunchID string
}

type UsageReceipt struct {
	Run               string             `json:"run"`
	Task              string             `json:"task"`
	Attempt           int                `json:"attempt"`
	Source            string             `json:"source"`
	LaunchID          string             `json:"launch_id"`
	Scope             string             `json:"scope"`
	Harness           string             `json:"harness"`
	Account           *string            `json:"account"`
	ReceiptID         string             `json:"receipt_id"`
	InputTokens       *int64             `json:"input_tokens,omitempty"`
	CachedInputTokens *int64             `json:"cached_input_tokens,omitempty"`
	CacheWriteTokens  *int64             `json:"cache_write_tokens,omitempty"`
	OutputTokens      *int64             `json:"output_tokens,omitempty"`
	ReasoningTokens   *int64             `json:"reasoning_tokens,omitempty"`
	CacheSemantic     string             `json:"cache_semantic"`
	ReasoningSemantic string             `json:"reasoning_semantic"`
	Coverage          string             `json:"coverage"`
	SyntheticZero     bool               `json:"synthetic_zero"`
	Model             string             `json:"model,omitempty"`
	Cumulative        *CumulativeCounter `json:"cumulative,omitempty"`
	Cost              *UsageCost         `json:"cost,omitempty"`
}

// CumulativeCounter is a separate counter series. Token fields describe
// receipt-local counts, and the counter does not identify a token field.
type CumulativeCounter struct {
	Generation string `json:"generation"`
	Baseline   *int64 `json:"baseline"`
	Value      *int64 `json:"value"`
	Previous   *int64 `json:"previous,omitempty"`
}

type UsageCost struct {
	Amount   *float64 `json:"amount,omitempty"`
	Currency string   `json:"currency"`
	Basis    string   `json:"basis"`
}

type UsageSummary struct {
	InputTokens              *int64
	CachedInputTokens        *int64
	CacheWriteTokens         *int64
	OutputTokens             *int64
	ReasoningTokens          *int64
	CacheSemantic            string
	ReasoningSemantic        string
	CacheTotalsAvailable     bool
	ReasoningTotalsAvailable bool
	Coverage                 string
	Models                   []string
	CumulativeDelta          *int64
	BilledCost               *UsageCost
	CostStatus               string
}

func ValidateUsageReceipt(expected UsageBinding, receipt UsageReceipt) error {
	for _, value := range []string{receipt.Run, receipt.Task, receipt.Source, receipt.LaunchID, receipt.Harness, receipt.ReceiptID} {
		if strings.TrimSpace(value) == "" {
			return errors.New("usage receipt is missing required correlation fields")
		}
	}
	if receipt.Attempt <= 0 || receipt.Scope != "attempt" {
		return errors.New("usage receipt requires a positive attempt and attempt scope")
	}
	if receipt.Run != expected.Run || receipt.Task != expected.Task || receipt.Attempt != expected.Attempt ||
		receipt.Harness != expected.Harness || receipt.LaunchID != expected.LaunchID ||
		receipt.Account == nil || strings.TrimSpace(*receipt.Account) != *receipt.Account ||
		strings.TrimSpace(expected.Account) != expected.Account || *receipt.Account != expected.Account {
		return errors.New("usage receipt does not match the attempt binding")
	}
	if !slices.Contains([]string{"subset_of_input", "disjoint_from_input", "unknown"}, receipt.CacheSemantic) ||
		!slices.Contains([]string{"subset_of_output", "disjoint_from_output", "unknown"}, receipt.ReasoningSemantic) ||
		!slices.Contains([]string{"complete", "partial", "unknown"}, receipt.Coverage) {
		return errors.New("usage receipt has invalid token semantics or coverage")
	}
	for _, count := range []*int64{receipt.InputTokens, receipt.CachedInputTokens, receipt.CacheWriteTokens, receipt.OutputTokens, receipt.ReasoningTokens} {
		if count != nil && *count < 0 {
			return errors.New("usage receipt has a negative token count")
		}
	}
	if receipt.CacheSemantic == "subset_of_input" && receipt.InputTokens != nil && receipt.CachedInputTokens != nil &&
		*receipt.CachedInputTokens > *receipt.InputTokens {
		return errors.New("usage receipt cached input exceeds total input")
	}
	if receipt.ReasoningSemantic == "subset_of_output" && receipt.OutputTokens != nil && receipt.ReasoningTokens != nil &&
		*receipt.ReasoningTokens > *receipt.OutputTokens {
		return errors.New("usage receipt reasoning exceeds total output")
	}
	if receipt.SyntheticZero {
		return errors.New("usage receipt contains synthetic zero counts")
	}
	if counter := receipt.Cumulative; counter != nil {
		if strings.TrimSpace(counter.Generation) == "" || counter.Baseline == nil || *counter.Baseline < 0 ||
			counter.Value == nil || *counter.Value < 0 || *counter.Value < *counter.Baseline ||
			(counter.Previous != nil && (*counter.Previous < *counter.Baseline || *counter.Value < *counter.Previous)) {
			return errors.New("usage receipt has an invalid or regressing cumulative counter")
		}
	}
	if cost := receipt.Cost; cost != nil {
		if !slices.Contains([]string{"provider_reported", "estimate", "unknown"}, cost.Basis) {
			return errors.New("usage receipt has an invalid cost basis")
		}
		if cost.Amount != nil && (math.IsNaN(*cost.Amount) || math.IsInf(*cost.Amount, 0) ||
			*cost.Amount < 0 || strings.TrimSpace(cost.Currency) == "") {
			return errors.New("usage receipt has an invalid cost amount or currency")
		}
	}
	return nil
}

// AggregateUsageReceipts accepts one attempt in observation order.
func AggregateUsageReceipts(expected UsageBinding, receipts []UsageReceipt) (UsageSummary, error) {
	summary := UsageSummary{Coverage: "unknown", CacheSemantic: "unknown", ReasoningSemantic: "unknown", CostStatus: "unavailable"}
	seen := make(map[string]UsageReceipt)
	var unique []UsageReceipt
	var highWater *CumulativeCounter
	var costs []UsageCost
	for _, receipt := range receipts {
		if err := ValidateUsageReceipt(expected, receipt); err != nil {
			return UsageSummary{}, err
		}
		if receipt.Cost != nil {
			cost := *receipt.Cost
			cost.Currency = strings.TrimSpace(cost.Currency)
			receipt.Cost = &cost
		}
		if prior, exists := seen[receipt.ReceiptID]; exists {
			if !reflect.DeepEqual(prior, receipt) {
				return UsageSummary{}, errors.New("conflicting payload for usage receipt ID")
			}
			continue
		}
		seen[receipt.ReceiptID] = receipt
		unique = append(unique, receipt)
		if counter := receipt.Cumulative; counter != nil {
			if highWater != nil && (counter.Generation != highWater.Generation ||
				*counter.Baseline != *highWater.Baseline || *counter.Value < *highWater.Value ||
				(counter.Previous != nil && *counter.Previous != *highWater.Value)) {
				return UsageSummary{}, errors.New("inconsistent usage counter series")
			}
			highWater = counter
		}
		if receipt.Cost != nil {
			costs = append(costs, *receipt.Cost)
		}
		if receipt.Model != "" {
			summary.Models = append(summary.Models, receipt.Model)
		}
		if len(unique) == 1 {
			summary.Coverage = receipt.Coverage
			summary.CacheSemantic = receipt.CacheSemantic
			summary.ReasoningSemantic = receipt.ReasoningSemantic
		}
		if receipt.Coverage == "partial" || (receipt.Coverage == "unknown" && summary.Coverage == "complete") {
			summary.Coverage = receipt.Coverage
		}
		if summary.CacheSemantic != receipt.CacheSemantic {
			summary.CacheSemantic = "mixed"
		}
		if summary.ReasoningSemantic != receipt.ReasoningSemantic {
			summary.ReasoningSemantic = "mixed"
		}
	}
	type tokenTotal struct {
		total **int64
		count *int64
	}
	present := make(map[**int64]int)
	for _, receipt := range unique {
		counts := []tokenTotal{
			{&summary.InputTokens, receipt.InputTokens},
			{&summary.OutputTokens, receipt.OutputTokens},
		}
		if summary.CacheSemantic != "mixed" {
			counts = append(counts,
				tokenTotal{&summary.CachedInputTokens, receipt.CachedInputTokens},
				tokenTotal{&summary.CacheWriteTokens, receipt.CacheWriteTokens})
		}
		if summary.ReasoningSemantic != "mixed" {
			counts = append(counts, tokenTotal{&summary.ReasoningTokens, receipt.ReasoningTokens})
		}
		for _, field := range counts {
			if field.count == nil {
				continue
			}
			if *field.total == nil {
				*field.total = new(int64)
			}
			if *field.count > math.MaxInt64-**field.total {
				return UsageSummary{}, errors.New("usage token total exceeds int64")
			}
			**field.total += *field.count
			present[field.total]++
		}
	}
	for _, count := range present {
		if count < len(unique) {
			summary.Coverage = "partial"
			break
		}
	}
	summary.CacheTotalsAvailable = summary.CachedInputTokens != nil || summary.CacheWriteTokens != nil
	summary.ReasoningTotalsAvailable = summary.ReasoningTokens != nil
	if highWater != nil {
		delta := *highWater.Value - *highWater.Baseline
		summary.CumulativeDelta = &delta
	}
	slices.Sort(summary.Models)
	summary.Models = slices.Compact(summary.Models)
	var err error
	summary.BilledCost, summary.CostStatus, err = aggregateUsageCost(len(unique), costs)
	if err != nil {
		return UsageSummary{}, err
	}
	return summary, nil
}

func aggregateUsageCost(uniqueCount int, costs []UsageCost) (*UsageCost, string, error) {
	if len(costs) == 0 {
		return nil, "unavailable", nil
	}
	first := costs[0]
	for _, cost := range costs {
		if cost.Basis != first.Basis {
			return nil, "mixed_basis", nil
		}
	}
	switch first.Basis {
	case "estimate":
		return nil, "estimate_only", nil
	case "unknown":
		return nil, "unavailable", nil
	}
	if len(costs) < uniqueCount {
		return nil, "unavailable", nil
	}
	for _, cost := range costs {
		if cost.Amount == nil {
			return nil, "unavailable", nil
		}
		if cost.Currency != first.Currency {
			return nil, "mixed_currency", nil
		}
	}
	var amount float64
	for _, cost := range costs {
		amount += *cost.Amount
	}
	if math.IsInf(amount, 0) {
		return nil, "", errors.New("usage cost total exceeds float64")
	}
	first.Amount = &amount
	return &first, "provider_reported", nil
}
