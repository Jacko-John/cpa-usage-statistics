package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/Jacko-John/cpa-usage-statistics/internal/protocol"
	"github.com/Jacko-John/cpa-usage-statistics/internal/quota"
)

func quotaGet() ([]byte, error) {
	store := currentStore()
	if store == nil {
		return protocol.OK(jsonManagementResponse(200, quota.StatusResponse{
			Keys:     map[string]quota.KeyRule{},
			Statuses: []quota.KeyStatus{},
		}))
	}
	return protocol.OK(jsonManagementResponse(200, store.QuotaStatus(time.Now().Unix())))
}

func quotaPut(req protocol.ManagementRequest) ([]byte, error) {
	store := currentStore()
	if store == nil {
		return protocol.OK(managementErrorResponse(400, "usage store unavailable"))
	}
	var body *quota.Config
	if len(req.Body) == 0 || json.Unmarshal(req.Body, &body) != nil || body == nil {
		return protocol.OK(managementErrorResponse(400, "invalid body"))
	}
	if body.Enabled {
		if schema := negotiatedSchemaVersion.Load(); schema > 0 && schema < 2 {
			return protocol.OK(managementErrorResponse(400, "quota enforcement requires host schema_version >= 2"))
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), insertTimeout)
	defer cancel()
	if _, err := store.SaveQuota(ctx, *body); err != nil {
		if errors.Is(err, quota.ErrConflict) {
			return protocol.OK(managementErrorResponse(409, err.Error()))
		}
		if errors.Is(err, quota.ErrInvalidConfig) {
			return protocol.OK(managementErrorResponse(400, err.Error()))
		}
		return protocol.OK(managementErrorResponse(500, "failed to save quota config"))
	}
	return protocol.OK(jsonManagementResponse(200, store.QuotaStatus(time.Now().Unix())))
}
