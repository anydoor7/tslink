package callerpolicy

import (
	"os"
	"regexp"
	"strconv"
	"testing"
)

// The contract states invariants and cites defaults.go for numbers; a number
// copied into it would drift from the constant it describes.
func TestContractCitesDefaultsInsteadOfCopyingThem(t *testing.T) {
	data, err := os.ReadFile("CONTRACT.md")
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	numbers := []int{DefaultMaxConcurrent, MaxMaxConcurrent, LimiterTableCapacity, MaxNoteRunes, MaxReasonRunes, MaxRulesPerService, MaxPathPrefixesPerRule, MaxBlocks, MaxPools, MaxPoolPorts, MaxUpstreamDenyPorts}
	for _, n := range numbers {
		if regexp.MustCompile(`\b` + strconv.Itoa(n) + `\b`).MatchString(text) {
			t.Errorf("CONTRACT.md repeats the default %d; cite defaults.go", n)
		}
	}
	for _, d := range []string{ApplyConfirmWait.String(), ConnCloseWait.String(), MaxLeaseTTL.String()} {
		if regexp.MustCompile(`\b` + regexp.QuoteMeta(d) + `\b`).MatchString(text) {
			t.Errorf("CONTRACT.md repeats the default %s; cite defaults.go", d)
		}
	}
	for _, marker := range []string{"**N1**", "**N2**", "**N3**", "**N4**", "**N5**", "**N6**", "defaults.go", "names.go"} {
		if !regexp.MustCompile(regexp.QuoteMeta(marker)).MatchString(text) {
			t.Errorf("CONTRACT.md lost %s", marker)
		}
	}
}
