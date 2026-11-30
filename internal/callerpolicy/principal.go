package callerpolicy

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	TagPrefix  = "tag:"
	NodePrefix = "node:"
)

var (
	tagPrincipalPattern  = regexp.MustCompile(`^tag:[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	nodePrincipalPattern = regexp.MustCompile(`^node:[A-Za-z0-9]{1,64}$`)
)

const maxTagPrincipalBytes = 63

// ValidatePrincipal accepts tag:<name> and node:<StableID>. People logins
// never name a machine caller.
func ValidatePrincipal(p string) error {
	switch {
	case strings.HasPrefix(p, TagPrefix):
		return ValidateTagPrincipal(p)
	case strings.HasPrefix(p, NodePrefix):
		return ValidateNodePrincipal(p)
	default:
		return fmt.Errorf("principal %q must be tag:<name> or node:<StableID>", p)
	}
}

// ValidateTagPrincipal accepts the strict Tailscale ACL tag grammar.
func ValidateTagPrincipal(p string) error {
	if len(p) > maxTagPrincipalBytes || !tagPrincipalPattern.MatchString(p) {
		return fmt.Errorf("invalid tag principal %q", p)
	}
	return nil
}

// ValidateNodePrincipal accepts node:<StableID>.
func ValidateNodePrincipal(p string) error {
	if !nodePrincipalPattern.MatchString(p) {
		return fmt.Errorf("invalid node principal %q: want node:<StableID>", p)
	}
	return nil
}

// ValidateText bounds a free-text field (note, reason) and refuses control
// characters and invalid UTF-8.
func ValidateText(field, value string, maxRunes int, required bool) error {
	if !utf8.ValidString(value) {
		return fmt.Errorf("%s is not valid UTF-8", field)
	}
	if required && strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s is required", field)
	}
	if utf8.RuneCountInString(value) > maxRunes {
		return fmt.Errorf("%s exceeds %d characters", field, maxRunes)
	}
	for _, r := range value {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' || isBidiControl(r) {
			return fmt.Errorf("%s contains a control character", field)
		}
	}
	return nil
}

// isBidiControl reports Unicode bidirectional formatting characters, which
// can make free text read differently in CLI and audit output.
func isBidiControl(r rune) bool {
	return (r >= '\u202A' && r <= '\u202E') || (r >= '\u2066' && r <= '\u2069') || r == '\u200E' || r == '\u200F'
}
