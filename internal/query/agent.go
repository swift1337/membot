package query

import (
	"fmt"
	"strings"
)

func normalizeAgent(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case "", "cursor", "claude", "codex", "opencode":
		return value, nil
	case "claude-code", "claudecode":
		return "claude", nil
	default:
		return "", fmt.Errorf("agent must be cursor, claude, codex, or opencode")
	}
}

func boolInt64(value bool) int64 {
	if value {
		return 1
	}
	return 0
}
