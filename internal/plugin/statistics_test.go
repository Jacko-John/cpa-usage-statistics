package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	usagemodel "github.com/Jacko-John/cpa-usage-statistics/internal/model"
	"github.com/Jacko-John/cpa-usage-statistics/internal/protocol"
	safetycontrol "github.com/Jacko-John/cpa-usage-statistics/internal/safety"
	"github.com/Jacko-John/cpa-usage-statistics/internal/statistics"
	"github.com/Jacko-John/cpa-usage-statistics/internal/testutil"
)

func TestUsageSummaryWithoutStoreUsesRequestedRateMinutes(t *testing.T) {
	useGlobalSafetyStore(t, nil, nil)
	for _, test := range []struct {
		rangeName   string
		rateMinutes int64
	}{
		{rangeName: "7h", rateMinutes: 420},
		{rangeName: "24h", rateMinutes: 1440},
		{rangeName: "7d", rateMinutes: 10080},
		{rangeName: "30d", rateMinutes: 43200},
		{rangeName: "all"},
	} {
		t.Run(test.rangeName, func(t *testing.T) {
			body, err := json.Marshal(usageSummaryRequest{Range: test.rangeName})
			if err != nil {
				t.Fatal(err)
			}
			response := callManagementForTest(t, protocol.ManagementRequest{
				Method: "POST",
				Path:   "/v0/management" + managementUsagePath,
				Body:   body,
			})
			if response.StatusCode != 200 {
				t.Fatalf("status = %d, body=%s", response.StatusCode, response.Body)
			}
			summary := testutil.DecodeUsageSummary(t, response.Body)
			if summary.Range != test.rangeName || summary.RateMinutes != test.rateMinutes {
				t.Fatalf("summary = %+v", summary)
			}
		})
	}
}

func TestQueryRecentEnforcesMaximumAndOrder(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	for index := 0; index < 105; index++ {
		id := fmt.Sprintf("record-%03d", index)
		if err := store.Insert(ctx, usagemodel.Record{
			ID:        id,
			Timestamp: base.Add(time.Duration(index) * time.Second),
			APIKey:    "client-key",
			Model:     "model-a",
		}); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}

	usage, err := store.QueryRecent(ctx, usagemodel.QueryRange{}, 1000)
	if err != nil {
		t.Fatalf("QueryRecent: %v", err)
	}
	details := usage["client-key"]["model-a"]
	if len(details) != 100 {
		t.Fatalf("recent details = %d, want 100", len(details))
	}
	if details[0].ID != "record-104" || details[len(details)-1].ID != "record-005" {
		t.Fatalf("recent order = %q ... %q", details[0].ID, details[len(details)-1].ID)
	}

	useGlobalSafetyStore(t, safety, store)
	response := callManagementForTest(t, protocol.ManagementRequest{
		Method: "GET",
		Path:   "/v0/management" + managementUsagePath,
		Query:  map[string][]string{"limit": {"1000"}},
	})
	if response.StatusCode != 200 {
		t.Fatalf("management events status = %d body=%s", response.StatusCode, response.Body)
	}
	var managedUsage usagemodel.APIUsage
	if err := json.Unmarshal(response.Body, &managedUsage); err != nil {
		t.Fatalf("unmarshal management events: %v", err)
	}
	if got := len(managedUsage["client-key"]["model-a"]); got != 100 {
		t.Fatalf("management events = %d, want 100", got)
	}

	body, err := json.Marshal(usageSummaryRequest{Range: "all"})
	if err != nil {
		t.Fatalf("marshal summary request: %v", err)
	}
	response = callManagementForTest(t, protocol.ManagementRequest{
		Method: "POST",
		Path:   "/v0/management" + managementUsagePath,
		Body:   body,
	})
	if response.StatusCode != 200 {
		t.Fatalf("management summary status = %d body=%s", response.StatusCode, response.Body)
	}
	if got := testutil.DecodeUsageSummary(t, response.Body).TotalRequests; got != 105 {
		t.Fatalf("management summary requests = %d, want 105", got)
	}
}

func TestUsagePricingManagementRoutes(t *testing.T) {
	var methods []string
	for _, route := range managementRegistration().Routes {
		if route.Path == managementPricingPath {
			methods = append(methods, route.Method)
		}
	}
	if len(methods) != 3 || methods[0] != "GET" || methods[1] != "PUT" || methods[2] != "PATCH" {
		t.Fatalf("pricing methods = %v", methods)
	}

	store := newTestStore(t)
	if err := store.Insert(t.Context(), usagemodel.Record{
		ID:        "record",
		Timestamp: time.Now().Add(-time.Minute),
		Model:     "model-a",
		Tokens:    usagemodel.TokenStats{InputTokens: 1_000_000, TotalTokens: 1_000_000},
	}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	useGlobalSafetyStore(t, safetycontrol.New(), store)
	pricing := statistics.Pricing{Prices: map[string]statistics.ModelPrice{"model-a": {Input: 2}}}
	body, err := json.Marshal(pricing)
	if err != nil {
		t.Fatalf("marshal pricing: %v", err)
	}
	response := callManagementForTest(t, protocol.ManagementRequest{
		Method: "PUT",
		Path:   "/v0/management" + managementPricingPath,
		Body:   body,
	})
	if response.StatusCode != 200 {
		t.Fatalf("pricing PUT status = %d body=%s", response.StatusCode, response.Body)
	}
	var updated statistics.Pricing
	if err := json.Unmarshal(response.Body, &updated); err != nil {
		t.Fatalf("unmarshal pricing PUT: %v", err)
	}
	_, wantKey := statistics.NormalizePricing(pricing)
	_, updatedKey := statistics.NormalizePricing(updated)
	if updatedKey != wantKey {
		t.Fatalf("pricing PUT response = %+v", updated)
	}

	response = callManagementForTest(t, protocol.ManagementRequest{
		Method: "GET",
		Path:   "/v0/management" + managementPricingPath,
	})
	if response.StatusCode != 200 {
		t.Fatalf("pricing GET status = %d body=%s", response.StatusCode, response.Body)
	}
	var loaded statistics.Pricing
	if err := json.Unmarshal(response.Body, &loaded); err != nil {
		t.Fatalf("unmarshal pricing GET: %v", err)
	}
	_, loadedKey := statistics.NormalizePricing(loaded)
	if loadedKey != wantKey {
		t.Fatalf("pricing GET response = %+v", loaded)
	}

	summaryBody, err := json.Marshal(usageSummaryRequest{Range: "all"})
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	response = callManagementForTest(t, protocol.ManagementRequest{
		Method: "POST",
		Path:   "/v0/management" + managementUsagePath,
		Body:   summaryBody,
	})
	if response.StatusCode != 200 {
		t.Fatalf("summary status = %d body=%s", response.StatusCode, response.Body)
	}
	testutil.AssertCost(t, testutil.DecodeUsageSummary(t, response.Body).TotalCost, 2)
}

func TestUsagePricingKeepsContextTierSwitchOnPanelSave(t *testing.T) {
	store := newTestStore(t)
	useGlobalSafetyStore(t, safetycontrol.New(), store)

	body, err := json.Marshal(statistics.Pricing{
		Prices: map[string]statistics.ModelPrice{
			"model-a": {Input: 2, ContextTiersEnabled: true},
			"model-b": {Input: 4, ContextTiersEnabled: false},
		},
	})
	if err != nil {
		t.Fatalf("marshal pricing: %v", err)
	}
	response := callManagementForTest(t, protocol.ManagementRequest{
		Method: "PUT",
		Path:   "/v0/management" + managementPricingPath,
		Body:   body,
	})
	if response.StatusCode != 200 {
		t.Fatalf("pricing PUT status = %d body=%s", response.StatusCode, response.Body)
	}
	var saved statistics.Pricing
	if err := json.Unmarshal(response.Body, &saved); err != nil {
		t.Fatalf("unmarshal pricing PUT: %v", err)
	}
	if !saved.Prices["model-a"].ContextTiersEnabled {
		t.Fatalf("context_tiers_enabled = false, want true")
	}

	// 管理面板只提交价格和倍率，未携带开关时应沿用已保存的值。
	panelBody, err := json.Marshal(map[string]any{
		"prices":           map[string]any{"model-a": map[string]any{"input": 3}, "model-b": map[string]any{"input": 4}},
		"tier_multipliers": []any{},
	})
	if err != nil {
		t.Fatalf("marshal panel pricing: %v", err)
	}
	response = callManagementForTest(t, protocol.ManagementRequest{
		Method: "PUT",
		Path:   "/v0/management" + managementPricingPath,
		Body:   panelBody,
	})
	if response.StatusCode != 200 {
		t.Fatalf("panel pricing PUT status = %d body=%s", response.StatusCode, response.Body)
	}
	var panelSaved statistics.Pricing
	if err := json.Unmarshal(response.Body, &panelSaved); err != nil {
		t.Fatalf("unmarshal panel pricing PUT: %v", err)
	}
	if !panelSaved.Prices["model-a"].ContextTiersEnabled || panelSaved.Prices["model-b"].ContextTiersEnabled {
		t.Fatalf("panel save dropped context_tiers_enabled: %+v", panelSaved)
	}
	if got := panelSaved.Prices["model-a"].Input; got != 3 {
		t.Fatalf("panel save price = %v, want 3", got)
	}
}

func TestUsagePricingSwitchPatchPreservesPricesAndRebuildsCost(t *testing.T) {
	store := newTestStore(t)
	useGlobalSafetyStore(t, nil, store)
	pricing := statistics.Pricing{
		Prices: map[string]statistics.ModelPrice{
			"model-a": {Input: 1, ContextTiersEnabled: true, ContextTiers: []statistics.ContextTierPrice{{Threshold: 100, Input: 10}}},
			"model-b": {Input: 1, ContextTiersEnabled: false, ContextTiers: []statistics.ContextTierPrice{{Threshold: 100, Input: 10}}},
		},
		TierMultipliers: []statistics.TierMultiplier{
			{Model: "model-a", Tier: "priority", Multiplier: 2},
			{Model: "model-b", Tier: "priority", Multiplier: 2},
		},
	}
	if _, err := store.UpdatePricing(t.Context(), pricing); err != nil {
		t.Fatal(err)
	}
	for _, model := range []string{"model-a", "model-b"} {
		if err := store.Insert(t.Context(), usagemodel.Record{
			ID: model, Timestamp: time.Now().Add(-time.Minute), Model: model, ServiceTier: "priority",
			Tokens: usagemodel.TokenStats{InputTokens: 1000, TotalTokens: 1000},
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, change := range []struct {
		model   string
		enabled bool
		cost    float64
	}{
		{"model-a", false, 0.004},
		{"model-b", true, 0.022},
		{"model-a", true, 0.04},
		{"model-b", false, 0.022},
	} {
		body, err := json.Marshal(map[string]any{"model": change.model, "context_tiers_enabled": change.enabled})
		if err != nil {
			t.Fatal(err)
		}
		response := callManagementForTest(t, protocol.ManagementRequest{
			Method: "PATCH", Path: "/v0/management" + managementPricingPath, Body: body,
		})
		if response.StatusCode != 200 {
			t.Fatalf("pricing PATCH status = %d body=%s", response.StatusCode, response.Body)
		}
		var updated statistics.Pricing
		if err := json.Unmarshal(response.Body, &updated); err != nil {
			t.Fatal(err)
		}
		price := pricing.Prices[change.model]
		price.ContextTiersEnabled = change.enabled
		pricing.Prices[change.model] = price
		_, wantKey := statistics.NormalizePricing(pricing)
		_, gotKey := statistics.NormalizePricing(updated)
		if gotKey != wantKey {
			t.Fatalf("switch PATCH replaced prices or multipliers: got=%s want=%s", gotKey, wantKey)
		}
		response = callManagementForTest(t, protocol.ManagementRequest{
			Method: "GET", Path: "/v0/management" + managementPricingPath,
		})
		var read struct {
			Prices map[string]struct {
				Enabled *bool `json:"contextTiersEnabled"`
			} `json:"prices"`
		}
		if err := json.Unmarshal(response.Body, &read); err != nil || read.Prices[change.model].Enabled == nil || *read.Prices[change.model].Enabled != change.enabled {
			t.Fatalf("GET must return an explicit switch: body=%s err=%v", response.Body, err)
		}
		summary, err := store.SummaryJSON("all", time.Now().Unix())
		if err != nil {
			t.Fatal(err)
		}
		testutil.AssertCost(t, testutil.DecodeUsageSummary(t, summary).TotalCost, change.cost)
	}
}

func TestUsagePricingSwitchPatchRequiresBoolean(t *testing.T) {
	store := newTestStore(t)
	useGlobalSafetyStore(t, nil, store)
	for _, body := range []string{"", "null", "{}", `{"context_tiers_enabled":true}`, `{"model":" ","context_tiers_enabled":true}`, `{"model":"model-a","context_tiers_enabled":null}`, `{"model":"model-a","context_tiers_enabled":"false"}`, `{"model":"model-a","context_tiers_enabled":0}`} {
		response := callManagementForTest(t, protocol.ManagementRequest{
			Method: "PATCH", Path: "/v0/management" + managementPricingPath, Body: []byte(body),
		})
		if response.StatusCode != 400 {
			t.Fatalf("body=%q status=%d, want 400", body, response.StatusCode)
		}
	}
	response := callManagementForTest(t, protocol.ManagementRequest{
		Method: "PATCH", Path: "/v0/management" + managementPricingPath,
		Body: []byte(`{"model":"missing","context_tiers_enabled":true}`),
	})
	if response.StatusCode != 404 || len(store.Pricing().Prices) != 0 {
		t.Fatal("unknown model must not create a price", response.StatusCode, store.Pricing())
	}
}
