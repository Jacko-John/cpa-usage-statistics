package plugin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/Jacko-John/cpa-usage-statistics/internal/config"
	usagemodel "github.com/Jacko-John/cpa-usage-statistics/internal/model"
	"github.com/Jacko-John/cpa-usage-statistics/internal/protocol"
	"github.com/Jacko-John/cpa-usage-statistics/internal/quota"
	safetycontrol "github.com/Jacko-John/cpa-usage-statistics/internal/safety"
	"github.com/Jacko-John/cpa-usage-statistics/internal/statistics"
)

func TestQuotaManagementRoutesAndInterception(t *testing.T) {
	if managementQuotaPath != "/plugins/jacko-usage-statistics/usage/quota" {
		t.Fatalf("quota path must not collide with the host's /plugins/:id/quota: %s", managementQuotaPath)
	}
	var methods []string
	for _, route := range managementRegistration().Routes {
		if route.Path == managementQuotaPath {
			methods = append(methods, route.Method)
		}
	}
	if len(methods) != 2 || methods[0] != "GET" || methods[1] != "PUT" {
		t.Fatalf("quota route methods = %v", methods)
	}

	store := newTestStore(t)
	limiter := configuredLimiter(t, store, config.Safety{})
	useGlobalSafetyStore(t, limiter, store)

	if _, err := store.UpdatePricing(t.Context(), statistics.Pricing{
		Prices: map[string]statistics.ModelPrice{
			"gpt-5": {Input: 10, Output: 20},
		},
	}); err != nil {
		t.Fatalf("UpdatePricing: %v", err)
	}

	now := time.Now().UTC()
	for _, rec := range []usagemodel.Record{
		{
			ID:        "q-1",
			Timestamp: now.Add(-10 * time.Minute),
			APIKey:    "sk-heavy",
			Provider:  "openai",
			Model:     "gpt-5",
			Tokens:    usagemodel.TokenStats{InputTokens: 600_000, TotalTokens: 600_000}, // $6
		},
		{
			ID:        "q-2",
			Timestamp: now.Add(-10 * time.Minute),
			APIKey:    "sk-exempt",
			Provider:  "openai",
			Model:     "gpt-5",
			Tokens:    usagemodel.TokenStats{InputTokens: 2_000_000, TotalTokens: 2_000_000}, // $20
		},
	} {
		if err := store.Insert(t.Context(), rec); err != nil {
			t.Fatalf("Insert %s: %v", rec.ID, err)
		}
	}

	// Reject malformed or invalid quota updates.
	for _, bad := range [][]byte{nil, []byte(`{`), []byte(`{"enabled":true,"default":{"cost_24h":-1}}`)} {
		resp := callManagementForTest(t, protocol.ManagementRequest{
			Method: "PUT",
			Path:   "/v0/management" + managementQuotaPath,
			Body:   bad,
		})
		if resp.StatusCode != 400 {
			t.Fatalf("bad PUT %s status = %d body=%s", bad, resp.StatusCode, resp.Body)
		}
	}

	// Save valid quota policy via management API.
	putBody, err := json.Marshal(quota.Config{
		Enabled: true,
		Default: quota.Limits{Cost24h: 5, Cost7d: 20},
		Keys: map[string]quota.KeyRule{
			"sk-exempt": {Exempt: true},
			"sk-high":   {Cost24h: 50},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	putResp := callManagementForTest(t, protocol.ManagementRequest{
		Method: "PUT",
		Path:   "/v0/management" + managementQuotaPath,
		Body:   putBody,
	})
	if putResp.StatusCode != 200 {
		t.Fatalf("PUT /quota status = %d body=%s", putResp.StatusCode, putResp.Body)
	}
	var status quota.StatusResponse
	if err := json.Unmarshal(putResp.Body, &status); err != nil {
		t.Fatalf("unmarshal PUT /quota: %v", err)
	}
	if !status.Enabled || status.Default.Cost24h != 5 || len(status.Statuses) != 3 {
		t.Fatalf("PUT /quota response = %+v", status)
	}

	// Exceeded key is blocked across protocols without leaking the key.
	for _, tc := range []struct {
		format string
		marker string
	}{
		{format: "openai", marker: `"code":"quota_exceeded"`},
		{format: "claude", marker: `"type":"rate_limit_error"`},
		{format: "gemini", marker: `"status":"RESOURCE_EXHAUSTED"`},
	} {
		resp := interceptForTest(t, requestInterceptRequest{
			SourceFormat: tc.format,
			Headers:      http.Header{"Authorization": {"Bearer sk-heavy"}},
		})
		if !resp.Terminate || resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("%s: response = %+v", tc.format, resp)
		}
		if !bytes.Contains(resp.ResponseBody, []byte(tc.marker)) {
			t.Fatalf("%s: body = %s, want %s", tc.format, resp.ResponseBody, tc.marker)
		}
		if bytes.Contains(resp.ResponseBody, []byte("sk-heavy")) {
			t.Fatalf("%s: body leaked api key: %s", tc.format, resp.ResponseBody)
		}
	}

	// Spoofed header cannot bypass CallerScope for an exceeded key authenticated via query param.
	spoofed := interceptForTest(t, requestInterceptRequest{
		SourceFormat: "gemini",
		Headers:      http.Header{"Authorization": {"Bearer fake-unused-key"}},
		CallerScope:  usagemodel.CallerScope("sk-heavy"),
	})
	if !spoofed.Terminate || spoofed.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("spoofed header bypassed quota: %+v", spoofed)
	}

	// Query-authenticated brand-new key (CallerScope set, no header) is allowed before spending.
	newQueryKey := interceptForTest(t, requestInterceptRequest{
		SourceFormat: "gemini",
		CallerScope:  usagemodel.CallerScope("sk-brand-new"),
	})
	if newQueryKey.Terminate {
		t.Fatalf("brand-new CallerScope key was rejected: %+v", newQueryKey)
	}

	// Exempt key passes even though it spent $20 > $5 default.
	exempt := interceptForTest(t, requestInterceptRequest{
		SourceFormat: "openai",
		Headers:      http.Header{"Authorization": {"Bearer sk-exempt"}},
		CallerScope:  usagemodel.CallerScope("sk-exempt"),
	})
	if exempt.Terminate {
		t.Fatalf("exempt key was blocked: %+v", exempt)
	}

	// Manual disable still takes precedence over quota (403 over 429).
	useSafetyLimiter(t, seedLimiter(t, config.Safety{}, map[string]usagemodel.SafetyState{
		"sk-heavy": {APIKey: "sk-heavy", ManualDisabled: true},
	}))
	disabled := interceptForTest(t, requestInterceptRequest{
		SourceFormat: "openai",
		Headers:      http.Header{"Authorization": {"Bearer sk-heavy"}},
		CallerScope:  usagemodel.CallerScope("sk-heavy"),
	})
	if !disabled.Terminate || disabled.StatusCode != http.StatusForbidden || !bytes.Contains(disabled.ResponseBody, []byte(safetycontrol.SafetyDisabledCode)) {
		t.Fatalf("manual disable did not take precedence: %+v", disabled)
	}

	// GET /quota returns persisted status.
	getResp := callManagementForTest(t, protocol.ManagementRequest{
		Method: "GET",
		Path:   "/v0/management" + managementQuotaPath,
	})
	if getResp.StatusCode != 200 {
		t.Fatalf("GET /quota status = %d body=%s", getResp.StatusCode, getResp.Body)
	}

	// Enabling quota on a schema 1 host (no RequestInterceptor) is rejected explicitly.
	previousSchema := negotiatedSchemaVersion.Swap(1)
	t.Cleanup(func() { negotiatedSchemaVersion.Store(previousSchema) })
	schema1Resp := callManagementForTest(t, protocol.ManagementRequest{
		Method: "PUT",
		Path:   "/v0/management" + managementQuotaPath,
		Body:   putBody,
	})
	if schema1Resp.StatusCode != 400 {
		t.Fatalf("schema 1 PUT /quota status = %d body=%s, want 400", schema1Resp.StatusCode, schema1Resp.Body)
	}
}

func TestQuotaRevisionRejectsStaleReplacement(t *testing.T) {
	store := newTestStore(t)
	useGlobalSafetyStore(t, configuredLimiter(t, store, config.Safety{}), store)
	read := func(path string) quota.StatusResponse {
		t.Helper()
		res := callManagementForTest(t, protocol.ManagementRequest{Method: "GET", Path: path})
		var snapshot quota.StatusResponse
		if res.StatusCode != 200 || json.Unmarshal(res.Body, &snapshot) != nil || snapshot.Revision == "" {
			t.Fatalf("missing quota revision for %s", path)
		}
		return snapshot
	}
	base := read(managementQuotaPath)
	write := func(amount float64) int {
		t.Helper()
		body, err := json.Marshal(quota.Config{Revision: base.Revision, Default: quota.Limits{Cost24h: amount}})
		if err != nil {
			t.Fatal(err)
		}
		return callManagementForTest(t, protocol.ManagementRequest{Method: "PUT", Path: managementQuotaPath, Body: body}).StatusCode
	}
	if code := write(5); code != 200 {
		t.Fatalf("initial write: %d", code)
	}
	if code := write(8); code != 409 {
		t.Fatalf("stale write: %d", code)
	}
	for _, path := range []string{managementQuotaPath, managementLegacyQuotaPath} {
		got := read(path)
		if got.Default.Cost24h != 5 || got.Revision == base.Revision {
			t.Fatalf("unexpected state after conflict: %+v", got)
		}
	}
}
