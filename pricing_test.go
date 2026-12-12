package main

import (
	"math"
	"path/filepath"
	"testing"
	"time"
)

func int64Ptr(v int64) *int64 { return &v }

func TestEstimateCostUSD(t *testing.T) {
	usage := tokenUsage{
		InputTokens:  int64Ptr(100_000),
		OutputTokens: int64Ptr(10_000),
		CachedTokens: int64Ptr(40_000),
	}
	cost := estimateCostUSD(defaultModelPricing, "gpt-5.4", usage)
	if cost == nil {
		t.Fatal("expected cost for gpt-5.4")
	}
	// (60k * 2.50 + 40k * 0.25 + 10k * 15.00) / 1e6
	want := (60_000*2.50 + 40_000*0.25 + 10_000*15.00) / 1e6
	if math.Abs(*cost-want) > 1e-9 {
		t.Fatalf("cost = %v, want %v", *cost, want)
	}
}

func TestEstimateCostUSDPrefixAndUnknown(t *testing.T) {
	usage := tokenUsage{InputTokens: int64Ptr(1000), OutputTokens: int64Ptr(1000)}
	if cost := estimateCostUSD(defaultModelPricing, "gpt-5.4-mini-2026-01-15", usage); cost == nil {
		t.Fatal("expected prefix match for dated gpt-5.4-mini id")
	}
	if cost := estimateCostUSD(defaultModelPricing, "unknown-model", usage); cost != nil {
		t.Fatalf("expected nil cost for unknown model, got %v", *cost)
	}
	if cost := estimateCostUSD(defaultModelPricing, "gpt-5.5", tokenUsage{}); cost != nil {
		t.Fatalf("expected nil cost without token counts, got %v", *cost)
	}
}

func TestEstimateCostUSDPricesGPT56CacheWrites(t *testing.T) {
	usage := tokenUsage{
		InputTokens:      int64Ptr(100_000),
		OutputTokens:     int64Ptr(10_000),
		CachedTokens:     int64Ptr(40_000),
		CacheWriteTokens: int64Ptr(20_000),
	}
	cost := estimateCostUSD(defaultModelPricing, "gpt-5.6-sol", usage)
	if cost == nil {
		t.Fatal("expected cost for gpt-5.6-sol")
	}
	// 40k normal input + 40k cache reads + 20k cache writes + 10k output.
	want := (40_000*4.00 + 40_000*0.40 + 20_000*4.00 + 10_000*20.00) / 1e6
	if math.Abs(*cost-want) > 1e-9 {
		t.Fatalf("cost = %v, want %v", *cost, want)
	}
}

func TestLookupModelPricingMatchesExactModel(t *testing.T) {
	pricing, ok := lookupModelPricing(defaultModelPricing, "gpt-5.4-mini")
	if !ok || pricing.InputPerM != 0.75 {
		t.Fatalf("expected gpt-5.4-mini pricing, got %+v ok=%t", pricing, ok)
	}
}

func TestLookupModelPricingAcceptsOnlyDatedSnapshots(t *testing.T) {
	for _, model := range []string{"gpt-5.4-2026-03-05", "gpt-5.4-mini-2026-01-15", "gpt-5.5-2026-04-23"} {
		if _, ok := lookupModelPricing(defaultModelPricing, model); !ok {
			t.Fatalf("expected pricing for dated snapshot %s", model)
		}
	}
	for _, model := range []string{"gpt-5.4-pro", "gpt-5.4-nano", "gpt-5.5-pro", "gpt-5.50", "gpt-5.4-2026-13-40"} {
		if pricing, ok := lookupModelPricing(defaultModelPricing, model); ok {
			t.Fatalf("unexpected prefix pricing for %s: %+v", model, pricing)
		}
	}
}

func TestLookupModelPricingGPT56(t *testing.T) {
	cases := map[string]float64{
		"gpt-5.6":       4.00,
		"gpt-5.6-sol":   4.00,
		"gpt-5.6-terra": 2.00,
		"gpt-5.6-luna":  0.20,
	}
	for model, wantInput := range cases {
		pricing, ok := lookupModelPricing(defaultModelPricing, model)
		if !ok || pricing.InputPerM != wantInput {
			t.Fatalf("%s: got %+v ok=%t, want InputPerM=%v", model, pricing, ok, wantInput)
		}
	}
}

func TestLookupModelPricingGPT6Astra(t *testing.T) {
	pricing, ok := lookupModelPricing(defaultModelPricing, "gpt-6-astra")
	if !ok {
		t.Fatal("expected pricing for gpt-6-astra")
	}
	if pricing.InputPerM != 10.00 || pricing.CachedPerM != 1.00 || pricing.CacheWritePerM != 10.00 || pricing.OutputPerM != 50.00 {
		t.Fatalf("unexpected gpt-6-astra pricing: %+v", pricing)
	}
	if pricing.LongContextThreshold != 0 {
		t.Fatalf("long-context threshold = %d, want no Codex multiplier", pricing.LongContextThreshold)
	}
}

func TestEstimateCostUSDPriorityTier(t *testing.T) {
	usage := tokenUsage{InputTokens: int64Ptr(1_000_000), OutputTokens: int64Ptr(1_000_000)}
	standard := estimateCostUSDForTier(defaultModelPricing, "gpt-6-astra", "default", usage)
	priority := estimateCostUSDForTier(defaultModelPricing, "gpt-6-astra", "priority", usage)
	fastAlias := estimateCostUSDForTier(defaultModelPricing, "gpt-6-astra", "fast", usage)
	if standard == nil || priority == nil || fastAlias == nil {
		t.Fatal("expected Astra cost estimates")
	}
	if math.Abs(*priority-*standard*2) > 1e-9 || math.Abs(*fastAlias-*standard*2) > 1e-9 {
		t.Fatalf("standard=%v priority=%v fast=%v, want priority and fast at 2x", *standard, *priority, *fastAlias)
	}
}

func TestAstraCodexAndAPIEquivalentPricing(t *testing.T) {
	usage := tokenUsage{
		InputTokens: int64Ptr(longContextThresholdTokens + 1), OutputTokens: int64Ptr(10_000),
		CacheWriteTokens: int64Ptr(20_000),
	}
	codex := estimateCostUSDForTier(defaultModelPricing, "gpt-6-astra", "", usage)
	api := estimateAPICostUSDForTier(defaultModelPricing, "gpt-6-astra", "", usage)
	if codex == nil || api == nil {
		t.Fatal("expected both Astra estimates")
	}
	codexWant := ((272_001-20_000)*10.00 + 20_000*10.00 + 10_000*50.00) / 1e6
	apiWant := (((272_001-20_000)*10.00+20_000*12.50)*2 + 10_000*50.00*1.5) / 1e6
	if math.Abs(*codex-codexWant) > 1e-9 || math.Abs(*api-apiWant) > 1e-9 {
		t.Fatalf("codex=%v api=%v, want codex=%v api=%v", *codex, *api, codexWant, apiWant)
	}
}

func TestEstimateCostUSDLongContextPremium(t *testing.T) {
	baseUsage := tokenUsage{
		InputTokens:      int64Ptr(longContextThresholdTokens),
		OutputTokens:     int64Ptr(10_000),
		CachedTokens:     int64Ptr(40_000),
		CacheWriteTokens: int64Ptr(20_000),
	}
	base := estimateCostUSD(defaultModelPricing, "gpt-5.6-sol", baseUsage)
	if base == nil {
		t.Fatal("expected base cost")
	}
	baseWant := ((272_000-40_000-20_000)*4.00 + 40_000*0.40 + 20_000*4.00 + 10_000*20.00) / 1e6
	if math.Abs(*base-baseWant) > 1e-9 {
		t.Fatalf("threshold cost = %v, want %v", *base, baseWant)
	}

	premiumUsage := baseUsage
	premiumUsage.InputTokens = int64Ptr(longContextThresholdTokens + 1)
	premium := estimateCostUSD(defaultModelPricing, "gpt-5.6-sol", premiumUsage)
	if premium == nil {
		t.Fatal("expected premium cost")
	}
	premiumWant := (((272_001-40_000-20_000)*4.00+40_000*0.40+20_000*4.00)*2 + 10_000*20.00*1.5) / 1e6
	if math.Abs(*premium-premiumWant) > 1e-9 {
		t.Fatalf("premium cost = %v, want %v", *premium, premiumWant)
	}
}

func TestRequestLogPersistenceRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "requests.jsonl")
	persist, err := openRequestLogFile(path)
	if err != nil {
		t.Fatal(err)
	}
	store := newRequestLogStore(10)
	store.persist = persist
	for i := 0; i < 3; i++ {
		store.add(requestLogEntry{Method: "POST", Path: "/v1/responses", Model: "gpt-5.5", Status: 200})
	}
	if err := persist.file.Close(); err != nil {
		t.Fatal(err)
	}

	entries, maxID, err := loadPersistedEntries(path, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || maxID != 3 {
		t.Fatalf("got %d entries maxID=%d, want 2 entries maxID=3", len(entries), maxID)
	}
	if entries[0].ID != 2 || entries[1].ID != 3 {
		t.Fatalf("expected last two entries, got ids %d, %d", entries[0].ID, entries[1].ID)
	}

	restored := newRequestLogStore(10)
	restored.restore(entries, maxID)
	snapshot := restored.snapshot(0)
	if snapshot.Retained != 2 || snapshot.TotalSeen != 3 {
		t.Fatalf("restored snapshot retained=%d total=%d, want 2 and 3", snapshot.Retained, snapshot.TotalSeen)
	}
}

func TestCostSummaryWindows(t *testing.T) {
	now := time.Date(2026, 6, 11, 12, 0, 0, 0, time.UTC)
	cost := 0.5
	persist, err := openRequestLogFile(filepath.Join(t.TempDir(), "requests.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := persist.file.Close(); err != nil {
			t.Errorf("close request log: %v", err)
		}
	})
	store := newRequestLogStore(10)
	store.persist = persist
	old := requestLogEntry{StartedAt: now.Add(-48 * time.Hour).Format(time.RFC3339Nano), NormalizedModel: "gpt-5.5", CostUSD: &cost, InputTokens: int64Ptr(100)}
	recent := requestLogEntry{StartedAt: now.Add(-time.Hour).Format(time.RFC3339Nano), NormalizedModel: "gpt-5.4", CostUSD: &cost, InputTokens: int64Ptr(200)}
	store.add(old)
	store.add(recent)

	summary, err := store.costSummary(now, false)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Source != "file" {
		t.Fatalf("source = %s, want file", summary.Source)
	}
	day := summary.Windows["24h"]
	if day.Requests != 1 || math.Abs(day.CostUSD-0.5) > 1e-9 || day.InputTokens != 200 {
		t.Fatalf("24h window = %+v, want 1 request / $0.5 / 200 input tokens", day)
	}
	all := summary.Windows["all"]
	if all.Requests != 2 || math.Abs(all.CostUSD-1.0) > 1e-9 || len(all.Models) != 2 {
		t.Fatalf("all window = %+v, want 2 requests / $1.0 / 2 models", all)
	}
}

func TestLoadPersistedEntriesMissingFile(t *testing.T) {
	entries, maxID, err := loadPersistedEntries(filepath.Join(t.TempDir(), "absent.jsonl"), 5)
	if err != nil || entries != nil || maxID != 0 {
		t.Fatalf("missing file should be empty, got entries=%v maxID=%d err=%v", entries, maxID, err)
	}
}

func TestLoadModelPricingOverride(t *testing.T) {
	t.Setenv("CODEX_AUTH_BROKER_PRICING", `{"my-model":{"input":1,"cached_input":0.1,"output":2}}`)
	table, err := loadModelPricing()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := table["my-model"]; !ok {
		t.Fatal("expected override model in table")
	}
	if table["my-model"].CacheWritePerM != table["my-model"].InputPerM {
		t.Fatalf("omitted cache_write should default to input price: %+v", table["my-model"])
	}
	if _, ok := table["gpt-5.5"]; !ok {
		t.Fatal("defaults should be preserved")
	}
}

func TestLoadModelPricingOverridePresenceAndNormalization(t *testing.T) {
	t.Setenv("CODEX_AUTH_BROKER_PRICING", `{" GPT-5.5 ":{"input":6,"cache_write":0},"Custom-Model":{"input":1,"cached_input":0,"output":2}}`)
	table, err := loadModelPricing()
	if err != nil {
		t.Fatal(err)
	}
	if got := table["gpt-5.5"]; got.InputPerM != 6 || got.CachedPerM != 0.5 || got.CacheWritePerM != 0 || got.OutputPerM != 30 {
		t.Fatalf("partial existing-model override = %+v", got)
	}
	custom, ok := lookupModelPricing(table, "CUSTOM-MODEL")
	if !ok {
		t.Fatal("case-normalized custom model was not found")
	}
	if custom.InputPerM != 1 || custom.CachedPerM != 0 || custom.CacheWritePerM != 1 || custom.OutputPerM != 2 {
		t.Fatalf("custom override = %+v", custom)
	}
}

func TestLoadModelPricingOverrideRejectsInvalidValues(t *testing.T) {
	tests := []string{
		`{"":{"input":1}}`,
		`{"model":{"input":-1}}`,
		`{"Model":{"input":1}," model ":{"output":2}}`,
	}
	for _, override := range tests {
		t.Run(override, func(t *testing.T) {
			t.Setenv("CODEX_AUTH_BROKER_PRICING", override)
			if _, err := loadModelPricing(); err == nil {
				t.Fatal("expected invalid pricing override to fail")
			}
		})
	}
}

func TestLookupModelPricingGPT6Family(t *testing.T) {
	cases := map[string]float64{"gpt-6-astra": 10.00, "gpt-6-sol": 2.00, "gpt-6-luna": 0.10, "gpt-6.1-sol": 2.00, "gpt-6.1-terra": 1.00, "gpt-6.2-astra": 8.00, "gpt-6.2-sol": 2.00, "gpt-6.3-astra": 8.00, "gpt-6.3-astra-2026-12-11": 8.00}
	for model, wantInput := range cases {
		pricing, ok := lookupModelPricing(defaultModelPricing, model)
		if !ok || pricing.InputPerM != wantInput {
			t.Fatalf("%s: got %+v ok=%t, want InputPerM=%v", model, pricing, ok, wantInput)
		}
		usage := tokenUsage{InputTokens: int64Ptr(longContextThresholdTokens + 1), OutputTokens: int64Ptr(1), CacheWriteTokens: int64Ptr(20_000)}
		codex := estimateCostUSDForTier(defaultModelPricing, model, "", usage)
		api := estimateAPICostUSDForTier(defaultModelPricing, model, "", usage)
		if codex == nil || api == nil || *api <= *codex {
			t.Fatalf("%s: codex=%v api=%v, want API long-context estimate above Codex", model, codex, api)
		}
	}
	// GPT-6.1 Sol over 272K input: the Codex estimate stays at list rates, the
	// API estimate applies 2x input, 1.5x output and the 1.25x cache-write rate.
	usage := tokenUsage{InputTokens: int64Ptr(300_000), CachedTokens: int64Ptr(100_000), CacheWriteTokens: int64Ptr(50_000), OutputTokens: int64Ptr(10_000)}
	codexWant := (150_000*2.00 + 100_000*0.10 + 50_000*2.00 + 10_000*10.00) / 1e6
	apiWant := ((150_000*2.00+100_000*0.10+50_000*2.50)*2 + 10_000*10.00*1.5) / 1e6
	if got := estimateCostUSDForTier(defaultModelPricing, "gpt-6.1-sol", "", usage); got == nil || math.Abs(*got-codexWant) > 1e-9 {
		t.Fatalf("gpt-6.1-sol codex estimate = %v, want %v", got, codexWant)
	}
	if got := estimateAPICostUSDForTier(defaultModelPricing, "gpt-6.1-sol", "", usage); got == nil || math.Abs(*got-apiWant) > 1e-9 {
		t.Fatalf("gpt-6.1-sol API estimate = %v, want %v", got, apiWant)
	}
}

func TestServiceTierCostMultiplier(t *testing.T) {
	usage := tokenUsage{InputTokens: int64Ptr(1_000_000), OutputTokens: int64Ptr(0)}
	base := estimateCostUSDForTier(defaultModelPricing, "gpt-6-astra", "", usage)
	for tier, want := range map[string]float64{"": 1, "default": 1, "flex": 1, "priority": 2, "fast": 2, "ultrafast": 6, " Ultrafast ": 6} {
		got := estimateCostUSDForTier(defaultModelPricing, "gpt-6-astra", tier, usage)
		if base == nil || got == nil || math.Abs(*got-*base*want) > 1e-9 {
			t.Fatalf("tier %q: got %v, want %vx base %v", tier, got, want, base)
		}
	}
	// Ultrafast GPT-6.1 Sol: 6x its $2 input / $10 output list rates.
	solUsage := tokenUsage{InputTokens: int64Ptr(1_000_000), OutputTokens: int64Ptr(1_000_000)}
	if got := estimateCostUSDForTier(defaultModelPricing, "gpt-6.1-sol", "ultrafast", solUsage); got == nil || math.Abs(*got-72) > 1e-9 {
		t.Fatalf("gpt-6.1-sol ultrafast: got %v, want 72", got)
	}
}
