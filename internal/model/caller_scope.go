package model

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

const callerScopePrefix = "cli-proxy-api:caller-scope:v1\x00"

// CallerScope matches CLIProxyAPI's session.CallerScope hash for an authenticated API key.
func CallerScope(apiKey string) string {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(callerScopePrefix + apiKey))
	return hex.EncodeToString(sum[:])
}
