package wire

import (
	"math"
	"strings"
)

// secretPrefixes start tokens and keys that must never be stored as label values.
var secretPrefixes = []string{
	"sk-ant-", "sk-proj-", "ghp_", "gho_", "ghs_", "github_pat_", "AKIA", "ASIA", "xox", "glpat-",
	"wts_", "wtt_", "wtm_", "wtg_", "wtl_",
}

// Scrub says why a label value must not be stored, or "" when it may. It refuses known token prefixes and
// long strings as random as a key: at least 24 characters with more than 4.5 bits of entropy each, which
// passes hex ids (at most 4 bits) and words but not base64 secrets.
func Scrub(value string) string {
	for _, p := range secretPrefixes {
		if strings.HasPrefix(value, p) {
			return "looks like a token (" + p + ")"
		}
	}
	if len(value) >= 24 && entropy(value) > 4.5 {
		return "looks like a secret (high entropy)"
	}
	return ""
}

func entropy(s string) float64 {
	counts := map[rune]int{}
	n := 0
	for _, r := range s {
		counts[r]++
		n++
	}
	var h float64
	for _, c := range counts {
		p := float64(c) / float64(n)
		h -= p * math.Log2(p)
	}
	return h
}
