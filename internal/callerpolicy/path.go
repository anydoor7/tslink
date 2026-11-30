package callerpolicy

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ErrPathNoncanonical is wrapped by every CheckPath refusal; the caller gate
// answers it with 400 path_noncanonical.
var ErrPathNoncanonical = errors.New(ReasonPathNoncanonical)

type pathError struct{ detail string }

func (e pathError) Error() string { return ReasonPathNoncanonical + ": " + e.detail }
func (e pathError) Unwrap() error { return ErrPathNoncanonical }

// CheckPath reports whether an escaped request path (r.URL.EscapedPath())
// has exactly one meaning. An accepted path is forwarded byte for byte; TSLink
// never decodes or rewrites it, so the form that matched a prefix is the form
// the backend receives. Refused: anything not starting with "/", a literal
// backslash or semicolon, an empty segment, a "." or ".." segment, an invalid
// percent escape, an escaped slash, backslash, dot, percent, semicolon or NUL, a
// segment of only dots and spaces (Windows trims trailing dots and spaces, so
// ".. " is ".."), and a decoded path that is not UTF-8 or holds a control
// character.
func CheckPath(escaped string) error {
	if !strings.HasPrefix(escaped, "/") {
		return pathError{"path must start with /"}
	}
	if strings.ContainsAny(escaped, `\;`) {
		return pathError{`path contains \ or ;`}
	}
	if strings.Contains(escaped, "//") {
		return pathError{"path contains an empty segment"}
	}
	decoded := make([]byte, 0, len(escaped))
	for i := 0; i < len(escaped); i++ {
		c := escaped[i]
		if c != '%' {
			decoded = append(decoded, c)
			continue
		}
		if i+2 >= len(escaped) || !isHex(escaped[i+1]) || !isHex(escaped[i+2]) {
			return pathError{"path contains an invalid percent escape"}
		}
		b := unhex(escaped[i+1])<<4 | unhex(escaped[i+2])
		switch b {
		case '/', '\\', '.', '%', ';', 0:
			return pathError{"path escapes a slash, backslash, dot, percent, semicolon or NUL"}
		}
		decoded = append(decoded, b)
		i += 2
	}
	for _, segment := range strings.Split(string(decoded[1:]), "/") {
		// Windows drops trailing dots and spaces from a name, so ".. " or
		// "..." is a parent segment to a Windows file API or a backend that
		// decodes before passing the path on.
		if segment != "" && strings.Trim(segment, ". ") == "" {
			return pathError{"path contains a dot segment"}
		}
	}
	if !utf8.Valid(decoded) {
		return pathError{"decoded path is not UTF-8"}
	}
	for _, r := range string(decoded) {
		if unicode.IsControl(r) {
			return pathError{"decoded path contains a control character"}
		}
	}
	return nil
}

// ValidatePathPrefix checks a rule's path prefix when it is written.
func ValidatePathPrefix(prefix string) error {
	if len(prefix) > MaxPathPrefixBytes {
		return errors.New("path prefix is too long")
	}
	if err := CheckPath(prefix); err != nil {
		return err
	}
	return nil
}

// PrefixMatches matches on segment boundaries over the escaped form. A prefix
// ending in "/" covers everything below it; any other prefix covers itself
// and everything below it ("/api" matches "/api" and "/api/x", never "/apix").
func PrefixMatches(prefix, escapedPath string) bool {
	if prefix == "" || !strings.HasPrefix(escapedPath, prefix) {
		return false
	}
	if strings.HasSuffix(prefix, "/") || len(escapedPath) == len(prefix) {
		return true
	}
	return escapedPath[len(prefix)] == '/'
}

func isHex(c byte) bool {
	return ('0' <= c && c <= '9') || ('a' <= c && c <= 'f') || ('A' <= c && c <= 'F')
}

func unhex(c byte) byte {
	switch {
	case '0' <= c && c <= '9':
		return c - '0'
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10
	default:
		return c - 'A' + 10
	}
}
