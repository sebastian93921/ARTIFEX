package server

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// validateFindingStatusReason rejects reasons that cannot be stored as JSONB
// audit snapshots or that hide behind whitespace. NUL is explicitly rejected
// because PostgreSQL JSONB cannot represent \u0000.
func validateFindingStatusReason(reason string) error {
	if !utf8.ValidString(reason) {
		return fmt.Errorf("reason must be valid UTF-8")
	}
	if strings.ContainsRune(reason, 0) {
		return fmt.Errorf("reason must not contain NUL")
	}
	for _, r := range reason {
		if unicode.IsControl(r) && r != '\t' && r != '\n' && r != '\r' {
			return fmt.Errorf("reason contains an unsupported control character")
		}
	}
	if utf8.RuneCountInString(reason) > maxFindingStatusReasonRunes {
		return fmt.Errorf("reason is too long; keep it under %d characters", maxFindingStatusReasonRunes)
	}
	return nil
}
