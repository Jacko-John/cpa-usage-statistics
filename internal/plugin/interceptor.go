package plugin

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	usagemodel "github.com/Jacko-John/cpa-usage-statistics/internal/model"
	"github.com/Jacko-John/cpa-usage-statistics/internal/protocol"
	"github.com/Jacko-John/cpa-usage-statistics/internal/quota"
	safetycontrol "github.com/Jacko-John/cpa-usage-statistics/internal/safety"
	"github.com/Jacko-John/cpa-usage-statistics/internal/storage"
)

type requestInterceptRequest struct {
	SourceFormat string
	Headers      http.Header
	CallerScope  string
}

type requestInterceptResponse struct {
	Terminate       bool
	StatusCode      int
	ResponseHeaders http.Header
	ResponseBody    []byte
}

type protocolError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Type    string `json:"type"`
}

type openAIProtocolErrorResponse struct {
	Error protocolError `json:"error"`
}

type claudeProtocolErrorResponse struct {
	Error protocolError `json:"error"`
	Type  string        `json:"type"`
}

type geminiErrorDetail struct {
	Type   string `json:"@type"`
	Reason string `json:"reason"`
}

type geminiProtocolError struct {
	Code    int                  `json:"code"`
	Details [1]geminiErrorDetail `json:"details"`
	Message string               `json:"message"`
	Status  string               `json:"status"`
}

type geminiProtocolErrorResponse struct {
	Error geminiProtocolError `json:"error"`
}

var emptyInterceptorEnvelope = []byte(`{"ok":true,"result":{}}`)

func interceptRequestBefore(request []byte) ([]byte, error) {
	var req requestInterceptRequest
	if err := json.Unmarshal(request, &req); err != nil {
		return nil, err
	}
	store := currentStore()
	safetyActive := safety.Active()
	quotaActive := store != nil && store.QuotaEnabled()
	if !safetyActive && !quotaActive {
		return emptyInterceptorEnvelope, nil
	}

	apiKey, apiKeyError := resolveInterceptAPIKey(req, store)
	switch apiKeyError {
	case safetycontrol.UnsupportedAPIKeyTransport:
		return terminatedRequest(req.SourceFormat, http.StatusUnauthorized, apiKeyError, "A supported API key request header is required.", 0)
	case safetycontrol.AmbiguousAPIKey:
		return terminatedRequest(req.SourceFormat, http.StatusBadRequest, apiKeyError, "Multiple different API keys were provided.", 0)
	}
	if apiKey == "" {
		return emptyInterceptorEnvelope, nil
	}

	now := time.Now().Unix()
	if safetyActive {
		decision := safety.InspectAPIKey(apiKey)
		if decision.ManualDisabled {
			return terminatedRequest(req.SourceFormat, http.StatusForbidden, safetycontrol.SafetyDisabledCode, safetycontrol.SafetyDisabledMessage, 0)
		}
		if decision.BlockedUntil > now {
			return terminatedRequest(req.SourceFormat, http.StatusTooManyRequests, safetycontrol.SafetyRateLimitedCode, safetycontrol.SafetyRateLimitedMessage, decision.BlockedUntil-now)
		}
	}
	if quotaActive {
		decision := store.CheckQuota(apiKey, now)
		if decision.Exceeded {
			return terminatedRequest(req.SourceFormat, http.StatusTooManyRequests, quota.QuotaExceededCode, decision.Message(), 0)
		}
	}
	return emptyInterceptorEnvelope, nil
}

func resolveInterceptAPIKey(req requestInterceptRequest, store *storage.Store) (string, string) {
	if scope := strings.TrimSpace(req.CallerScope); scope != "" {
		if store != nil {
			if apiKey, ok := store.ResolveAPIKeyScope(scope); ok {
				return apiKey, ""
			}
		}
		if apiKey, ok := safety.ResolveScope(scope); ok {
			return apiKey, ""
		}
		if headerKey, errCode := safetycontrol.ExtractAPIKey(req.Headers); errCode == "" && usagemodel.CallerScope(headerKey) == scope {
			return headerKey, ""
		}
		return "", ""
	}
	return safetycontrol.ExtractAPIKey(req.Headers)
}

func interceptRequestAfter([]byte) ([]byte, error) {
	return emptyInterceptorEnvelope, nil
}

func terminatedRequest(sourceFormat string, status int, code, message string, retryAfter int64) ([]byte, error) {
	body, err := protocolErrorBody(sourceFormat, status, code, message)
	if err != nil {
		return nil, err
	}
	headers := http.Header{"Content-Type": {"application/json"}}
	if retryAfter > 0 {
		headers.Set("Retry-After", strconv.FormatInt(retryAfter, 10))
	}
	return protocol.OK(requestInterceptResponse{
		Terminate:       true,
		StatusCode:      status,
		ResponseHeaders: headers,
		ResponseBody:    body,
	})
}

func protocolErrorBody(sourceFormat string, status int, code, message string) ([]byte, error) {
	errorType := "invalid_request_error"
	switch status {
	case http.StatusUnauthorized:
		errorType = "authentication_error"
	case http.StatusForbidden:
		errorType = "permission_error"
	case http.StatusTooManyRequests:
		errorType = "rate_limit_error"
	}
	err := protocolError{Code: code, Message: message, Type: errorType}

	format := strings.TrimSpace(sourceFormat)
	switch {
	case strings.EqualFold(format, "claude"):
		return json.Marshal(claudeProtocolErrorResponse{Error: err, Type: "error"})
	case strings.EqualFold(format, "gemini"):
		geminiStatus := "INVALID_ARGUMENT"
		switch status {
		case http.StatusUnauthorized:
			geminiStatus = "UNAUTHENTICATED"
		case http.StatusForbidden:
			geminiStatus = "PERMISSION_DENIED"
		case http.StatusTooManyRequests:
			geminiStatus = "RESOURCE_EXHAUSTED"
		}
		return json.Marshal(geminiProtocolErrorResponse{Error: geminiProtocolError{
			Code: status,
			Details: [1]geminiErrorDetail{{
				Type:   "type.googleapis.com/google.rpc.ErrorInfo",
				Reason: code,
			}},
			Message: message,
			Status:  geminiStatus,
		}})
	default:
		return json.Marshal(openAIProtocolErrorResponse{Error: err})
	}
}
