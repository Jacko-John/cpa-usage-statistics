package quota

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"

	usagemodel "github.com/Jacko-John/cpa-usage-statistics/internal/model"
	"github.com/google/uuid"
)

const (
	QuotaExceededCode = "quota_exceeded"
	Window24h         = "24h"
	Window7d          = "7d"
	Window30d         = "30d"
)

var ErrInvalidConfig = errors.New("invalid quota config")
var ErrConflict = errors.New("quota configuration changed")

// Limits defines rolling USD spending limits; 0 means unlimited.
type Limits struct {
	Cost24h float64 `json:"cost_24h"`
	Cost7d  float64 `json:"cost_7d"`
	Cost30d float64 `json:"cost_30d"`
}

// KeyRule overrides default limits for one API key.
type KeyRule struct {
	Exempt  bool    `json:"exempt"`
	Cost24h float64 `json:"cost_24h"`
	Cost7d  float64 `json:"cost_7d"`
	Cost30d float64 `json:"cost_30d"`
}

// Config persists the plugin's USD quota policy.
type Config struct {
	// Revision is a write precondition. NormalizeConfig excludes it from persistent data.
	Revision string             `json:"revision,omitempty"`
	Enabled  bool               `json:"enabled"`
	Default  Limits             `json:"default"`
	Keys     map[string]KeyRule `json:"keys"`
}

// Usage holds an API key's current rolling USD spend.
type Usage struct {
	Cost24h float64 `json:"cost_24h"`
	Cost7d  float64 `json:"cost_7d"`
	Cost30d float64 `json:"cost_30d"`
}

// Decision describes whether a request exceeded its quota.
type Decision struct {
	Exceeded bool
	Window   string
	Limit    float64
	Spent    float64
}

// Message returns a protocol-safe error message without leaking the API key.
func (d Decision) Message() string {
	if !d.Exceeded {
		return ""
	}
	if d.Limit > 0 && d.Limit < 0.01 {
		return fmt.Sprintf("API key %s cost quota ($%.4f) exceeded.", d.Window, d.Limit)
	}
	return fmt.Sprintf("API key %s cost quota ($%.2f) exceeded.", d.Window, d.Limit)
}

// KeyStatus reports live spend and effective quota status for one API key.
type KeyStatus struct {
	APIKey         string  `json:"api_key"`
	Cost24h        float64 `json:"cost_24h"`
	Cost7d         float64 `json:"cost_7d"`
	Cost30d        float64 `json:"cost_30d"`
	Exempt         bool    `json:"exempt"`
	Custom         bool    `json:"custom"`
	Effective      Limits  `json:"effective"`
	Exceeded       bool    `json:"exceeded"`
	ExceededWindow string  `json:"exceeded_window,omitempty"`
}

// StatusResponse is returned by GET/PUT /usage/quota.
type StatusResponse struct {
	Revision string             `json:"revision"`
	Enabled  bool               `json:"enabled"`
	Default  Limits             `json:"default"`
	Keys     map[string]KeyRule `json:"keys"`
	Statuses []KeyStatus        `json:"statuses"`
}

// NormalizeConfig validates and normalizes a quota configuration.
func NormalizeConfig(cfg Config) (Config, error) {
	defaultLimits, err := normalizeLimits("default", cfg.Default)
	if err != nil {
		return Config{}, err
	}
	normalized := Config{
		Enabled: cfg.Enabled,
		Default: defaultLimits,
		Keys:    make(map[string]KeyRule, len(cfg.Keys)),
	}
	for rawKey, rule := range cfg.Keys {
		key := strings.TrimSpace(rawKey)
		if key == "" {
			return Config{}, fmt.Errorf("%w: api key cannot be empty", ErrInvalidConfig)
		}
		if _, duplicate := normalized.Keys[key]; duplicate {
			return Config{}, fmt.Errorf("%w: duplicate api key", ErrInvalidConfig)
		}
		if rule.Exempt {
			normalized.Keys[key] = KeyRule{Exempt: true}
			continue
		}
		limits, err := normalizeLimits("key rule", Limits{
			Cost24h: rule.Cost24h,
			Cost7d:  rule.Cost7d,
			Cost30d: rule.Cost30d,
		})
		if err != nil {
			return Config{}, err
		}
		normalized.Keys[key] = KeyRule{
			Exempt:  false,
			Cost24h: limits.Cost24h,
			Cost7d:  limits.Cost7d,
			Cost30d: limits.Cost30d,
		}
	}
	return normalized, nil
}

func normalizeLimits(scope string, limits Limits) (Limits, error) {
	normalize := func(name string, value float64) (float64, error) {
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
			return 0, fmt.Errorf("%w: %s %s must be a non-negative finite number", ErrInvalidConfig, scope, name)
		}
		if value == 0 {
			return 0, nil
		}
		return value, nil
	}
	var err error
	if limits.Cost24h, err = normalize("cost_24h", limits.Cost24h); err != nil {
		return Limits{}, err
	}
	if limits.Cost7d, err = normalize("cost_7d", limits.Cost7d); err != nil {
		return Limits{}, err
	}
	if limits.Cost30d, err = normalize("cost_30d", limits.Cost30d); err != nil {
		return Limits{}, err
	}
	return limits, nil
}

// Manager holds the active in-memory quota policy and CallerScope index.
type Manager struct {
	mu     sync.RWMutex
	config Config
	scopes map[string]string
}

func NewManager(cfg Config) *Manager {
	normalized, err := NormalizeConfig(cfg)
	if err != nil {
		normalized = Config{Keys: map[string]KeyRule{}}
	}
	m := &Manager{}
	m.Replace(normalized)
	return m
}

func (m *Manager) Replace(cfg Config) {
	keys := make(map[string]KeyRule, len(cfg.Keys))
	scopes := make(map[string]string, len(cfg.Keys))
	for key, rule := range cfg.Keys {
		keys[key] = rule
		if scope := usagemodel.CallerScope(key); scope != "" {
			scopes[scope] = key
		}
	}
	m.mu.Lock()
	m.config = Config{
		Revision: uuid.NewString(),
		Enabled:  cfg.Enabled,
		Default:  cfg.Default,
		Keys:     keys,
	}
	m.scopes = scopes
	m.mu.Unlock()
}

func (m *Manager) Enabled() bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	enabled := m.config.Enabled
	m.mu.RUnlock()
	return enabled
}

func (m *Manager) Revision() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.config.Revision
}

func (m *Manager) Config() Config {
	if m == nil {
		return Config{Keys: map[string]KeyRule{}}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	keys := make(map[string]KeyRule, len(m.config.Keys))
	for key, rule := range m.config.Keys {
		keys[key] = rule
	}
	return Config{
		Revision: m.config.Revision,
		Enabled:  m.config.Enabled,
		Default:  m.config.Default,
		Keys:     keys,
	}
}

func (m *Manager) ResolveScope(scope string) (string, bool) {
	if m == nil || scope == "" {
		return "", false
	}
	m.mu.RLock()
	key, ok := m.scopes[scope]
	m.mu.RUnlock()
	return key, ok
}

// Evaluate checks one API key's spend against the active policy.
func (m *Manager) Evaluate(apiKey string, usage Usage) Decision {
	if m == nil {
		return Decision{}
	}
	m.mu.RLock()
	enabled := m.config.Enabled
	if !enabled {
		m.mu.RUnlock()
		return Decision{}
	}
	limits, exempt, _ := effectiveLimitsLocked(m.config, apiKey)
	m.mu.RUnlock()
	if exempt {
		return Decision{}
	}
	_, decision := evaluateLimits(usage, limits)
	return decision
}

// Snapshot returns the current config paired with live status for all known keys.
func (m *Manager) Snapshot(usageByKey map[string]Usage) StatusResponse {
	cfg := m.Config()
	allKeys := make(map[string]struct{}, len(usageByKey)+len(cfg.Keys))
	for key := range usageByKey {
		if trimmed := strings.TrimSpace(key); trimmed != "" {
			allKeys[trimmed] = struct{}{}
		}
	}
	for key := range cfg.Keys {
		allKeys[key] = struct{}{}
	}

	statuses := make([]KeyStatus, 0, len(allKeys))
	for key := range allKeys {
		usage := usageByKey[key]
		limits, exempt, custom := effectiveLimitsLocked(cfg, key)
		var decision Decision
		if cfg.Enabled && !exempt {
			usage, decision = evaluateLimits(usage, limits)
		}
		statuses = append(statuses, KeyStatus{
			APIKey:         key,
			Cost24h:        usage.Cost24h,
			Cost7d:         usage.Cost7d,
			Cost30d:        usage.Cost30d,
			Exempt:         exempt,
			Custom:         custom,
			Effective:      limits,
			Exceeded:       decision.Exceeded,
			ExceededWindow: decision.Window,
		})
	}
	sort.Slice(statuses, func(i, j int) bool {
		if statuses[i].Exceeded != statuses[j].Exceeded {
			return statuses[i].Exceeded
		}
		if statuses[i].Cost24h != statuses[j].Cost24h {
			return statuses[i].Cost24h > statuses[j].Cost24h
		}
		if statuses[i].Cost7d != statuses[j].Cost7d {
			return statuses[i].Cost7d > statuses[j].Cost7d
		}
		return statuses[i].APIKey < statuses[j].APIKey
	})

	return StatusResponse{
		Revision: cfg.Revision,
		Enabled:  cfg.Enabled,
		Default:  cfg.Default,
		Keys:     cfg.Keys,
		Statuses: statuses,
	}
}

func effectiveLimitsLocked(cfg Config, apiKey string) (Limits, bool, bool) {
	if rule, ok := cfg.Keys[strings.TrimSpace(apiKey)]; ok {
		if rule.Exempt {
			return Limits{}, true, true
		}
		return Limits{
			Cost24h: rule.Cost24h,
			Cost7d:  rule.Cost7d,
			Cost30d: rule.Cost30d,
		}, false, true
	}
	return cfg.Default, false, false
}

// Use the limit for both display and enforcement when summation leaves only
// a rounding error. Relative tolerance preserves even very small quotas.
func alignSpend(spent, limit float64) float64 {
	const relativeTolerance = 1e-12
	if spent < limit && limit-spent <= limit*relativeTolerance {
		return limit
	}
	return spent
}

func evaluateLimits(usage Usage, limits Limits) (Usage, Decision) {
	usage.Cost24h = alignSpend(usage.Cost24h, limits.Cost24h)
	usage.Cost7d = alignSpend(usage.Cost7d, limits.Cost7d)
	usage.Cost30d = alignSpend(usage.Cost30d, limits.Cost30d)

	if limits.Cost24h > 0 && usage.Cost24h >= limits.Cost24h {
		return usage, Decision{Exceeded: true, Window: Window24h, Limit: limits.Cost24h, Spent: usage.Cost24h}
	}
	if limits.Cost7d > 0 && usage.Cost7d >= limits.Cost7d {
		return usage, Decision{Exceeded: true, Window: Window7d, Limit: limits.Cost7d, Spent: usage.Cost7d}
	}
	if limits.Cost30d > 0 && usage.Cost30d >= limits.Cost30d {
		return usage, Decision{Exceeded: true, Window: Window30d, Limit: limits.Cost30d, Spent: usage.Cost30d}
	}
	return usage, Decision{}
}
