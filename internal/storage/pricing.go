package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/Jacko-John/cpa-usage-statistics/internal/statistics"
)

const pricingRowName = "current"

const createUsagePricingSQL = `CREATE TABLE IF NOT EXISTS usage_pricing (
	name TEXT PRIMARY KEY,
	config BLOB NOT NULL
) WITHOUT ROWID`

func (s *Store) loadUsagePricing(ctx context.Context) (statistics.Pricing, error) {
	var encoded []byte
	err := s.db.QueryRowContext(
		ctx,
		"SELECT config FROM usage_pricing WHERE name = ?",
		pricingRowName,
	).Scan(&encoded)
	if err == sql.ErrNoRows {
		pricing, _ := statistics.NormalizePricing(statistics.Pricing{})
		return pricing, nil
	}
	if err != nil {
		return statistics.Pricing{}, fmt.Errorf("usage sqlite load pricing: %w", err)
	}
	var saved struct {
		Prices map[string]struct {
			statistics.ModelPrice
			Enabled *bool `json:"contextTiersEnabled"`
		} `json:"prices"`
		TierMultipliers []statistics.TierMultiplier `json:"tier_multipliers"`
		LegacyEnabled   *bool                       `json:"context_tiers_enabled"`
	}
	if err := json.Unmarshal(encoded, &saved); err != nil {
		return statistics.Pricing{}, fmt.Errorf("usage sqlite decode pricing: %w", err)
	}
	pricing := statistics.Pricing{
		Prices:          make(map[string]statistics.ModelPrice, len(saved.Prices)),
		TierMultipliers: saved.TierMultipliers,
	}
	for model, value := range saved.Prices {
		price := value.ModelPrice
		// Released versions applied context tiers unconditionally. Preserve that
		// behavior for stored legacy prices; newly added models still default off.
		price.ContextTiersEnabled = true
		if saved.LegacyEnabled != nil {
			price.ContextTiersEnabled = *saved.LegacyEnabled
		}
		if value.Enabled != nil {
			price.ContextTiersEnabled = *value.Enabled
		}
		pricing.Prices[model] = price
	}
	pricing, _ = statistics.NormalizePricing(pricing)
	return pricing, nil
}

func saveUsagePricing(ctx context.Context, exec SQLExecer, pricingKey string) error {
	if _, err := exec.ExecContext(ctx, `
INSERT INTO usage_pricing (name, config)
VALUES (?, ?)
ON CONFLICT(name) DO UPDATE SET config = excluded.config
`, pricingRowName, []byte(pricingKey)); err != nil {
		return fmt.Errorf("usage sqlite save pricing: %w", err)
	}
	return nil
}

func (s *Store) Pricing() statistics.Pricing {
	return s.statistics.Pricing()
}

// PricingPatch replaces supplied rates and tiers, preserving existing model switches.
// ContextTiersEnabled explicitly updates the named models. Empty collection pointers
// clear the corresponding prices or multipliers; nil pointers retain their latest values.
type PricingPatch struct {
	Prices              *map[string]statistics.ModelPrice
	TierMultipliers     *[]statistics.TierMultiplier
	ContextTiersEnabled map[string]bool
}

var ErrModelPriceNotFound = errors.New("model price not found")

// UpdatePricing replaces the complete pricing configuration.
func (s *Store) UpdatePricing(ctx context.Context, pricing statistics.Pricing) (statistics.Pricing, error) {
	switches := make(map[string]bool, len(pricing.Prices))
	for model, price := range pricing.Prices {
		if model = strings.TrimSpace(model); model != "" {
			switches[model] = price.ContextTiersEnabled
		}
	}
	return s.PatchPricing(ctx, PricingPatch{
		Prices:              &pricing.Prices,
		TierMultipliers:     &pricing.TierMultipliers,
		ContextTiersEnabled: switches,
	})
}

// PatchPricing merges changes while holding the rebuild lock so omitted fields cannot
// restore stale values after another pricing update finishes.
func (s *Store) PatchPricing(ctx context.Context, patch PricingPatch) (statistics.Pricing, error) {
	s.rebuildMu.Lock()
	defer s.rebuildMu.Unlock()
	pricing := s.statistics.Pricing()
	if patch.Prices != nil {
		prices := make(map[string]statistics.ModelPrice, len(*patch.Prices))
		for model, price := range *patch.Prices {
			model = strings.TrimSpace(model)
			if model == "" {
				continue
			}
			price.ContextTiersEnabled = pricing.Prices[model].ContextTiersEnabled
			prices[model] = price
		}
		pricing.Prices = prices
	} else if len(patch.ContextTiersEnabled) != 0 {
		pricing.Prices = maps.Clone(pricing.Prices)
	}
	if patch.TierMultipliers != nil {
		pricing.TierMultipliers = *patch.TierMultipliers
	}
	for model, enabled := range patch.ContextTiersEnabled {
		price, exists := pricing.Prices[model]
		if !exists {
			return statistics.Pricing{}, fmt.Errorf("%w: %s", ErrModelPriceNotFound, model)
		}
		price.ContextTiersEnabled = enabled
		pricing.Prices[model] = price
	}
	pricing, pricingKey := statistics.NormalizePricing(pricing)
	if s.statistics.PricingKey() == pricingKey {
		return pricing, nil
	}

	readerPath := filepath.ToSlash(s.path)
	// file URL 中的 Windows 盘符路径必须以斜杠开头。
	if filepath.VolumeName(s.path) != "" && !strings.HasPrefix(readerPath, "/") {
		readerPath = "/" + readerPath
	}
	readerURL := &url.URL{Scheme: "file", Path: readerPath, RawQuery: "mode=ro"}
	reader, err := sql.Open("sqlite", readerURL.String())
	if err != nil {
		return statistics.Pricing{}, fmt.Errorf("usage sqlite open statistics reader: %w", err)
	}
	reader.SetMaxOpenConns(1)
	defer func() { _ = reader.Close() }()
	if err := reader.PingContext(ctx); err != nil {
		return statistics.Pricing{}, fmt.Errorf("usage sqlite connect statistics reader: %w", err)
	}

	var snapshot *sql.Tx
	if err := s.WithConn(ctx, func(_ *sql.Conn) error {
		var beginErr error
		snapshot, beginErr = reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if beginErr != nil {
			return fmt.Errorf("usage sqlite begin statistics snapshot: %w", beginErr)
		}
		var exists int
		if err := snapshot.QueryRowContext(
			ctx,
			"SELECT EXISTS(SELECT 1 FROM usage_records)",
		).Scan(&exists); err != nil {
			return fmt.Errorf("usage sqlite establish statistics snapshot: %w", err)
		}
		s.statistics.BeginPricingRebuild()
		return nil
	}); err != nil {
		if snapshot != nil {
			_ = snapshot.Rollback()
		}
		return statistics.Pricing{}, err
	}

	pending := true
	defer func() {
		if pending {
			s.statistics.CancelPricingRebuild()
		}
	}()

	now := time.Now().Unix()
	next := statistics.NewAccumulator(now, pricing, pricingKey)
	if err := statistics.ScanStatisticsRecords(ctx, snapshot, func(record statistics.Entry) {
		next.AddRecord(record, now)
	}); err != nil {
		_ = snapshot.Rollback()
		return statistics.Pricing{}, err
	}
	if err := snapshot.Commit(); err != nil {
		return statistics.Pricing{}, fmt.Errorf("usage sqlite finish statistics snapshot: %w", err)
	}

	if err := s.WithConn(ctx, func(conn *sql.Conn) error {
		// 到期周期先按旧价格封存；尚未结束的周期随后读取重建后的共享统计。
		if err := s.settleNotifications(ctx, conn, time.Now().Unix()); err != nil {
			return err
		}
		if err := saveUsagePricing(ctx, conn, pricingKey); err != nil {
			return err
		}
		s.statistics.FinishPricingRebuild(next)
		pending = false
		return nil
	}); err != nil {
		return statistics.Pricing{}, err
	}
	return pricing, nil
}
