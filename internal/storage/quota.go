package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/Jacko-John/cpa-usage-statistics/internal/quota"
	"github.com/Jacko-John/cpa-usage-statistics/internal/statistics"
)

const quotaRowName = "current"

const createAPIKeyQuotaSQL = `CREATE TABLE IF NOT EXISTS api_key_quota (
	name TEXT PRIMARY KEY,
	config BLOB NOT NULL
) WITHOUT ROWID`

func (s *Store) loadQuotaConfig(ctx context.Context) (quota.Config, error) {
	var encoded []byte
	err := s.db.QueryRowContext(
		ctx,
		"SELECT config FROM api_key_quota WHERE name = ?",
		quotaRowName,
	).Scan(&encoded)
	if err == sql.ErrNoRows {
		return quota.Config{Keys: map[string]quota.KeyRule{}}, nil
	}
	if err != nil {
		return quota.Config{}, fmt.Errorf("usage sqlite load quota: %w", err)
	}
	var cfg quota.Config
	if err := json.Unmarshal(encoded, &cfg); err != nil {
		return quota.Config{}, fmt.Errorf("usage sqlite decode quota: %w", err)
	}
	return quota.NormalizeConfig(cfg)
}

// SaveQuota persists the quota policy and updates memory only after commit succeeds.
func (s *Store) SaveQuota(ctx context.Context, cfg quota.Config) (quota.Config, error) {
	if s == nil || s.db == nil {
		return quota.Config{}, fmt.Errorf("usage sqlite store is nil")
	}
	normalized, err := quota.NormalizeConfig(cfg)
	if err != nil {
		return quota.Config{}, err
	}
	encoded, err := json.Marshal(normalized)
	if err != nil {
		return quota.Config{}, fmt.Errorf("usage sqlite encode quota: %w", err)
	}
	if err := s.WithConn(ctx, func(conn *sql.Conn) error {
		// The writer connection serializes this check, the commit and the revision change.
		if cfg.Revision != "" && cfg.Revision != s.quota.Revision() {
			return quota.ErrConflict
		}
		_, execErr := conn.ExecContext(ctx, `
INSERT INTO api_key_quota (name, config)
VALUES (?, ?)
ON CONFLICT(name) DO UPDATE SET config = excluded.config
`, quotaRowName, encoded)
		if execErr != nil {
			return fmt.Errorf("usage sqlite save quota: %w", execErr)
		}
		s.quota.Replace(normalized)
		return nil
	}); err != nil {
		return quota.Config{}, err
	}
	return normalized, nil
}

func (s *Store) QuotaEnabled() bool {
	if s == nil || s.quota == nil {
		return false
	}
	return s.quota.Enabled()
}

func (s *Store) QuotaConfig() quota.Config {
	if s == nil || s.quota == nil {
		return quota.Config{Keys: map[string]quota.KeyRule{}}
	}
	return s.quota.Config()
}

func (s *Store) CheckQuota(apiKey string, now int64) quota.Decision {
	if s == nil || s.quota == nil || !s.quota.Enabled() {
		return quota.Decision{}
	}
	costs := s.statistics.APIKeyCosts(apiKey, now)
	return s.quota.Evaluate(apiKey, toQuotaUsage(costs))
}

func (s *Store) QuotaStatus(now int64) quota.StatusResponse {
	if s == nil || s.quota == nil {
		return quota.StatusResponse{
			Keys:     map[string]quota.KeyRule{},
			Statuses: []quota.KeyStatus{},
		}
	}
	raw := s.statistics.AllAPIKeyCosts(now)
	usageByKey := make(map[string]quota.Usage, len(raw))
	for key, costs := range raw {
		usageByKey[key] = toQuotaUsage(costs)
	}
	return s.quota.Snapshot(usageByKey)
}

func (s *Store) ResolveAPIKeyScope(scope string) (string, bool) {
	if s == nil || scope == "" {
		return "", false
	}
	if key, ok := s.statistics.LookupAPIKeyByScope(scope); ok {
		return key, true
	}
	if s.quota != nil {
		if key, ok := s.quota.ResolveScope(scope); ok {
			return key, true
		}
	}
	return "", false
}

func toQuotaUsage(costs statistics.APIKeyCostWindow) quota.Usage {
	return quota.Usage{
		Cost24h: costs.Cost24h,
		Cost7d:  costs.Cost7d,
		Cost30d: costs.Cost30d,
	}
}
