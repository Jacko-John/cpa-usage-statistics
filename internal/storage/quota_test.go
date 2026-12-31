package storage_test

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	usagemodel "github.com/Jacko-John/cpa-usage-statistics/internal/model"
	"github.com/Jacko-John/cpa-usage-statistics/internal/quota"
	"github.com/Jacko-John/cpa-usage-statistics/internal/statistics"
	"github.com/Jacko-John/cpa-usage-statistics/internal/storage"
)

func TestStoreQuotaPersistenceAndLiveCostCheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	store, err := storage.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	_, err = store.UpdatePricing(t.Context(), statistics.Pricing{
		Prices: map[string]statistics.ModelPrice{
			"gpt-5": {Input: 10, Output: 20},
		},
	})
	if err != nil {
		t.Fatalf("UpdatePricing: %v", err)
	}

	now := time.Now().UTC()
	// 1M input at $10/M = $10 within 24h; 500k input at $10/M = $5 from 3 days ago.
	records := []usagemodel.Record{
		{
			ID:        "rec-recent",
			Timestamp: now.Add(-2 * time.Hour),
			APIKey:    "sk-alice",
			Provider:  "openai",
			Model:     "gpt-5",
			Tokens:    usagemodel.TokenStats{InputTokens: 1_000_000, TotalTokens: 1_000_000},
		},
		{
			ID:        "rec-3d",
			Timestamp: now.Add(-72 * time.Hour),
			APIKey:    "sk-alice",
			Provider:  "openai",
			Model:     "gpt-5",
			Tokens:    usagemodel.TokenStats{InputTokens: 500_000, TotalTokens: 500_000},
		},
		{
			ID:        "rec-anon",
			Timestamp: now.Add(-1 * time.Hour),
			APIKey:    "",
			Provider:  "openai",
			Model:     "gpt-5",
			Tokens:    usagemodel.TokenStats{InputTokens: 1_000_000, TotalTokens: 1_000_000},
		},
	}
	for _, record := range records {
		if err := store.Insert(t.Context(), record); err != nil {
			t.Fatalf("Insert %s: %v", record.ID, err)
		}
	}

	saved, err := store.SaveQuota(t.Context(), quota.Config{
		Enabled: true,
		Default: quota.Limits{Cost24h: 12, Cost7d: 14, Cost30d: 50},
		Keys: map[string]quota.KeyRule{
			"sk-rule-only": {Cost24h: 2},
		},
	})
	if err != nil {
		t.Fatalf("SaveQuota: %v", err)
	}
	if !saved.Enabled || saved.Default.Cost7d != 14 {
		t.Fatalf("saved quota = %+v", saved)
	}
	if _, err := store.SaveQuota(t.Context(), quota.Config{Default: quota.Limits{Cost24h: -1}}); !errors.Is(err, quota.ErrInvalidConfig) {
		t.Fatalf("invalid SaveQuota err = %v", err)
	}
	if !store.QuotaEnabled() {
		t.Fatal("invalid SaveQuota mutated active state")
	}

	// Reload from SQLite to confirm persistence and scope recovery.
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := storage.Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	if !reopened.QuotaEnabled() {
		t.Fatal("quota enabled state did not persist")
	}
	if key, ok := reopened.ResolveAPIKeyScope(usagemodel.CallerScope("sk-alice")); !ok || key != "sk-alice" {
		t.Fatalf("ResolveAPIKeyScope(sk-alice) = %q, %v", key, ok)
	}
	if key, ok := reopened.ResolveAPIKeyScope(usagemodel.CallerScope("sk-rule-only")); !ok || key != "sk-rule-only" {
		t.Fatalf("ResolveAPIKeyScope(sk-rule-only) = %q, %v", key, ok)
	}

	decision := reopened.CheckQuota("sk-alice", now.Unix())
	if !decision.Exceeded || decision.Window != quota.Window7d {
		t.Fatalf("CheckQuota(sk-alice) = %+v, want 7d exceeded ($15 >= $14)", decision)
	}

	status := reopened.QuotaStatus(now.Unix())
	if len(status.Statuses) != 2 {
		t.Fatalf("statuses = %+v, want only real api keys (sk-alice, sk-rule-only)", status.Statuses)
	}
	if status.Statuses[0].APIKey != "sk-alice" || status.Statuses[0].Cost24h != 10 || status.Statuses[0].Cost7d != 15 {
		t.Fatalf("alice status = %+v", status.Statuses[0])
	}

	// Deleting all records for an unconfigured key prunes its scope and status row.
	ids := usagemodel.NewStableStringSet(2)
	ids.Add("rec-recent")
	ids.Add("rec-3d")
	if _, err := reopened.Delete(t.Context(), ids); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, ok := reopened.ResolveAPIKeyScope(usagemodel.CallerScope("sk-alice")); ok {
		t.Fatal("deleted key scope was not pruned")
	}
	afterDelete := reopened.QuotaStatus(now.Unix())
	if len(afterDelete.Statuses) != 1 || afterDelete.Statuses[0].APIKey != "sk-rule-only" {
		t.Fatalf("statuses after delete = %+v", afterDelete.Statuses)
	}
}
