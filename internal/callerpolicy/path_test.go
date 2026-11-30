package callerpolicy

import (
	"errors"
	"net/url"
	"strings"
	"testing"
)

func TestCheckPathTable(t *testing.T) {
	accept := []string{
		"/",
		"/api/",
		"/api/v1/items",
		"/api/v1/items/",
		"/a%20b",
		"/caf%C3%A9",
		"/%E4%BD%A0%E5%A5%BD",
		"/a-b_c~d",
		"/a%41",
		"/x.y/z..w/.hidden",
		"/a:b@c!$&'()*+,=",
	}
	for _, p := range accept {
		if err := CheckPath(p); err != nil {
			t.Errorf("CheckPath(%q) = %v, want nil", p, err)
		}
	}
	reject := map[string]string{
		"":              "empty",
		"api":           "relative",
		"*":             "asterisk form",
		"/a//b":         "empty segment",
		"//":            "leading empty segment",
		"/a/./b":        "dot segment",
		"/a/../b":       "dotdot segment",
		"/..":           "trailing dotdot",
		"/.":            "trailing dot",
		"/a/..%20/b":    "dotdot with trailing space (Windows trims it)",
		"/a/.. /b":      "dotdot with literal trailing space",
		"/a/.../b":      "three dots (Windows trims to empty)",
		"/a/. ./b":      "dots and spaces only",
		"/a\\b":         "literal backslash",
		"/a;b":          "semicolon",
		"/a;jsessionid": "matrix param",
		"/a%2fb":        "escaped slash lower",
		"/a%2Fb":        "escaped slash upper",
		"/a%5cb":        "escaped backslash",
		"/a%5Cb":        "escaped backslash upper",
		"/%2e%2e/x":     "escaped dots",
		"/a%2E":         "escaped dot upper",
		"/a%252fb":      "double encoded slash",
		"/a%25":         "escaped percent",
		"/a%00":         "escaped NUL",
		"/api/..%3B/x":  "escaped semicolon",
		"/a%3bb":        "escaped semicolon lower",
		"/a%":           "truncated escape",
		"/a%2":          "short escape",
		"/a%zz":         "invalid hex",
		"/a%C3":         "invalid UTF-8 after decode",
		"/a%FF":         "invalid UTF-8 byte",
		"/a%0A":         "escaped LF",
		"/a%7F":         "escaped DEL",
		"/a%C2%85":      "C1 control NEL",
		"/a\tb":         "raw tab",
		"/a\x00b":       "raw NUL",
	}
	for p, why := range reject {
		err := CheckPath(p)
		if err == nil {
			t.Errorf("CheckPath(%q) [%s] = nil, want refusal", p, why)
			continue
		}
		if !errors.Is(err, ErrPathNoncanonical) {
			t.Errorf("CheckPath(%q) error %v does not wrap ErrPathNoncanonical", p, err)
		}
	}
}

func TestPrefixMatchesSegmentBoundary(t *testing.T) {
	cases := []struct {
		prefix, path string
		want         bool
	}{
		{"/api/", "/api/x", true},
		{"/api/", "/api/", true},
		{"/api/", "/api", false},
		{"/api/", "/apix", false},
		{"/api", "/api", true},
		{"/api", "/api/x", true},
		{"/api", "/apix", false},
		{"/api", "/ap", false},
		{"/", "/anything", true},
		{"", "/x", false},
		{"/API", "/api", false},
		{"/aA", "/a%41", false},
	}
	for _, c := range cases {
		if got := PrefixMatches(c.prefix, c.path); got != c.want {
			t.Errorf("PrefixMatches(%q, %q) = %v, want %v", c.prefix, c.path, got, c.want)
		}
	}
}

// FuzzCheckPath holds the property the caller gate relies on: an accepted
// path decodes to one cleaned path with no traversal, and a matching prefix
// still contains the decoded path at a segment boundary.
func FuzzCheckPath(f *testing.F) {
	for _, seed := range []string{"/", "/api/x", "/a%2fb", "/%2e%2e/", "/a//b", "/caf%C3%A9", "/a/../b", "/a\\b", "/api%2F..%2Fadmin", "/api/..%3B/admin", "/api/..%20/admin", "/api/. ./x"} {
		f.Add(seed, "/api/")
	}
	f.Fuzz(func(t *testing.T, p, prefix string) {
		if CheckPath(p) != nil {
			return
		}
		decoded, err := url.PathUnescape(p)
		if err != nil {
			t.Fatalf("accepted %q does not decode: %v", p, err)
		}
		for _, seg := range strings.Split(decoded, "/")[1:] {
			if seg != "" && strings.Trim(seg, ". ") == "" {
				t.Fatalf("accepted %q decodes to a dot segment: %q", p, decoded)
			}
		}
		if strings.ContainsAny(decoded, `\;`+"\x00") || strings.Contains(decoded, "//") {
			t.Fatalf("accepted %q decodes to ambiguous %q", p, decoded)
		}
		if strings.Count(decoded, "/") != strings.Count(p, "/") {
			t.Fatalf("accepted %q gained a slash when decoded: %q", p, decoded)
		}
		if ValidatePathPrefix(prefix) != nil || !PrefixMatches(prefix, p) {
			return
		}
		decodedPrefix, err := url.PathUnescape(prefix)
		if err != nil || !strings.HasPrefix(decoded, decodedPrefix) {
			t.Fatalf("prefix %q matched %q but decoded %q is outside %q", prefix, p, decoded, decodedPrefix)
		}
	})
}
