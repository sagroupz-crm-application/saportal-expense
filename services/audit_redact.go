package services

import (
	"encoding/json"
	"strings"
)

// sensitiveAuditKey matches credential-bearing fields while preserving useful
// security state such as must_change_password and password_policy.
func sensitiveAuditKey(key string) bool {
	normalized := strings.ToLower(strings.TrimSpace(key))
	normalized = strings.NewReplacer("-", "_", ".", "_", " ", "_").Replace(normalized)
	switch normalized {
	case "must_change_password", "password_policy", "password_changed", "password_reset":
		return false
	}
	compact := strings.ReplaceAll(normalized, "_", "")
	switch compact {
	case "password", "passwordhash", "currentpassword", "newpassword", "temporarypassword", "secret", "clientsecret", "signingsecret", "token", "accesstoken", "refreshtoken", "csrftoken", "credential", "credentials", "authorization", "apikey":
		return true
	}
	for _, part := range strings.Split(normalized, "_") {
		switch part {
		case "password", "secret", "token", "credential", "credentials", "authorization", "apikey":
			return true
		}
	}
	return strings.Contains(normalized, "api_key") || strings.HasSuffix(normalized, "hash") && strings.Contains(normalized, "password")
}

func redactAuditValue(value any) any {
	switch current := value.(type) {
	case map[string]any:
		for key, child := range current {
			if sensitiveAuditKey(key) {
				current[key] = "[REDACTED]"
			} else {
				current[key] = redactAuditValue(child)
			}
		}
		return current
	case []any:
		for index, child := range current {
			current[index] = redactAuditValue(child)
		}
		return current
	default:
		return value
	}
}

// RedactAuditJSON recursively removes credential values before persistence or
// API output. Invalid JSON is discarded rather than risking an unredacted log.
func RedactAuditJSON(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	var value any
	if json.Unmarshal([]byte(raw), &value) != nil {
		return ""
	}
	encoded, err := json.Marshal(redactAuditValue(value))
	if err != nil {
		return ""
	}
	return string(encoded)
}
