package quota

import (
	"errors"
	"math"
	"strings"
	"testing"

	usagemodel "github.com/Jacko-John/cpa-usage-statistics/internal/model"
)

func TestNormalizeConfigValidation(t *testing.T) {
	invalid := []Config{
		{Default: Limits{Cost24h: -1}},
		{Default: Limits{Cost7d: math.NaN()}},
		{Default: Limits{Cost30d: math.Inf(1)}},
		{Keys: map[string]KeyRule{"   ": {Cost24h: 1}}},
		{Keys: map[string]KeyRule{"k": {Cost24h: 1}, " k ": {Cost24h: 2}}},
		{Keys: map[string]KeyRule{"k": {Cost7d: -0.01}}},
	}
	for i, cfg := range invalid {
		if _, err := NormalizeConfig(cfg); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("case %d: err = %v, want ErrInvalidConfig", i, err)
		}
	}

	normalized, err := NormalizeConfig(Config{
		Enabled: true,
		Default: Limits{Cost24h: 5, Cost7d: 20},
		Keys: map[string]KeyRule{
			" admin ": {Exempt: true, Cost24h: 99},
			" alice ": {Cost24h: 15, Cost7d: 50, Cost30d: 100},
		},
	})
	if err != nil {
		t.Fatalf("NormalizeConfig: %v", err)
	}
	if !normalized.Keys["admin"].Exempt || normalized.Keys["admin"].Cost24h != 0 {
		t.Fatalf("exempt rule was not normalized: %+v", normalized.Keys["admin"])
	}
	if normalized.Keys["alice"] != (KeyRule{Cost24h: 15, Cost7d: 50, Cost30d: 100}) {
		t.Fatalf("alice rule = %+v", normalized.Keys["alice"])
	}
}

func TestQuotaAtAccumulatedLimit(t *testing.T) {
	var spent float64
	for range 10 {
		spent += 0.1
	}
	usage := Usage{Cost24h: spent, Cost7d: spent, Cost30d: spent}
	for _, tc := range []struct {
		limits Limits
		window string
	}{
		{Limits{Cost24h: 1}, Window24h},
		{Limits{Cost7d: 1}, Window7d},
		{Limits{Cost30d: 1}, Window30d},
	} {
		manager := NewManager(Config{Enabled: true, Default: tc.limits})
		decision := manager.Evaluate("client", usage)
		if !decision.Exceeded || decision.Window != tc.window || decision.Spent != 1 {
			t.Errorf("%s: ten $0.10 charges should reach $1, got %+v", tc.window, decision)
		}
		status := manager.Snapshot(map[string]Usage{"client": usage}).Statuses[0]
		cost := map[string]float64{Window24h: status.Cost24h, Window7d: status.Cost7d, Window30d: status.Cost30d}
		if !status.Exceeded || status.ExceededWindow != tc.window || cost[tc.window] != 1 {
			t.Errorf("%s: inconsistent quota status: %+v", tc.window, status)
		}
	}
}

func TestQuotaPreservesSmallBalances(t *testing.T) {
	for _, tc := range []struct{ spent, limit float64 }{
		{0, 1e-14},
		{9e-15, 1e-14},
		{0.999999999, 1},
		{1, 0},
	} {
		manager := NewManager(Config{Enabled: true, Default: Limits{Cost24h: tc.limit}})
		if d := manager.Evaluate("client", Usage{Cost24h: tc.spent}); d.Exceeded {
			t.Errorf("spent %g with limit %g should pass: %+v", tc.spent, tc.limit, d)
		}
	}
}

func TestManagerEvaluateAndSnapshot(t *testing.T) {
	manager := NewManager(Config{
		Enabled: true,
		Default: Limits{Cost24h: 5, Cost7d: 20, Cost30d: 60},
		Keys: map[string]KeyRule{
			"sk-exempt": {Exempt: true},
			"sk-custom": {Cost24h: 10, Cost7d: 0, Cost30d: 100},
		},
	})

	if key, ok := manager.ResolveScope(usagemodel.CallerScope("sk-custom")); !ok || key != "sk-custom" {
		t.Fatalf("ResolveScope = %q, %v", key, ok)
	}

	if decision := manager.Evaluate("sk-exempt", Usage{Cost24h: 999}); decision.Exceeded {
		t.Fatalf("exempt key should not exceed: %+v", decision)
	}
	if decision := manager.Evaluate("sk-default", Usage{Cost24h: 4.99, Cost7d: 19.99, Cost30d: 59.99}); decision.Exceeded {
		t.Fatalf("under-limit default key should pass: %+v", decision)
	}
	if decision := manager.Evaluate("sk-default", Usage{Cost24h: 5, Cost7d: 25}); !decision.Exceeded || decision.Window != Window24h {
		t.Fatalf("expected 24h exceeded: %+v", decision)
	} else if strings.Contains(decision.Message(), "sk-default") {
		t.Fatalf("error message leaked api key: %s", decision.Message())
	}
	if decision := manager.Evaluate("sk-default", Usage{Cost24h: 2, Cost7d: 20}); !decision.Exceeded || decision.Window != Window7d {
		t.Fatalf("expected 7d exceeded: %+v", decision)
	}
	if decision := manager.Evaluate("sk-custom", Usage{Cost24h: 8, Cost7d: 50, Cost30d: 99}); decision.Exceeded {
		t.Fatalf("custom key with 7d=0 should ignore default 7d limit: %+v", decision)
	}
	if decision := manager.Evaluate("sk-custom", Usage{Cost24h: 8, Cost7d: 50, Cost30d: 100}); !decision.Exceeded || decision.Window != Window30d {
		t.Fatalf("expected custom key 30d exceeded: %+v", decision)
	}

	snapshot := manager.Snapshot(map[string]Usage{
		"sk-heavy":  {Cost24h: 6, Cost7d: 12, Cost30d: 12},
		"sk-normal": {Cost24h: 1, Cost7d: 3, Cost30d: 3},
	})
	if len(snapshot.Statuses) != 4 {
		t.Fatalf("statuses len = %d, want 4: %+v", len(snapshot.Statuses), snapshot.Statuses)
	}
	if snapshot.Statuses[0].APIKey != "sk-heavy" || !snapshot.Statuses[0].Exceeded || snapshot.Statuses[0].ExceededWindow != Window24h {
		t.Fatalf("first status = %+v", snapshot.Statuses[0])
	}

	manager.Replace(Config{Enabled: false, Default: Limits{Cost24h: 1}, Keys: map[string]KeyRule{}})
	if decision := manager.Evaluate("sk-heavy", Usage{Cost24h: 100}); decision.Exceeded {
		t.Fatalf("disabled quota should allow: %+v", decision)
	}

	negZero, err := NormalizeConfig(Config{Default: Limits{Cost24h: math.Copysign(0, -1)}})
	if err != nil {
		t.Fatalf("NormalizeConfig(-0): %v", err)
	}
	if math.Signbit(negZero.Default.Cost24h) {
		t.Fatal("negative zero was not normalized to positive zero")
	}

	tiny := Decision{Exceeded: true, Window: Window24h, Limit: 0.004, Spent: 0.005}
	if got := tiny.Message(); got != "API key 24h cost quota ($0.0040) exceeded." {
		t.Fatalf("tiny decision message = %q", got)
	}
}
