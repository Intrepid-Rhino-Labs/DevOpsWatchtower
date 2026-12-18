package wire

import (
	"strings"
	"testing"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

func TestCheckDisplayName(t *testing.T) {
	for _, ok := range []string{"Check Bertha", "a", "7", "web-1.eu_west", "A b C", strings.Repeat("ab", 20)} {
		if err := CheckDisplayName(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for what, bad := range map[string]string{
		"empty": "", "too long": strings.Repeat("ab", 20) + "c", "leading space": " a", "trailing space": "a ",
		"leading hyphen": "-a", "trailing dot": "a.", "two spaces": "a  b", "newline": "a\nBcc: x", "carriage return": "a\rb",
		"tab": "a\tb", "nul": "a\x00b", "html": "<b>a</b>", "quote": `a"b`, "slash": "a/b", "colon": "probe:a",
		"right-to-left override": "a\u202eb", "zero width": "a\u200bb", "cyrillic a": "Check B\u0430rtha", "accent": "C\u00e9sar",
		"invalid utf-8": "a\xffb", "token": "wtt_abc", "random key": "q7ZpX2mVt9LsB4nRk8WcY1dG",
	} {
		if CheckDisplayName(bad) == nil {
			t.Errorf("%s: %q accepted", what, bad)
		}
	}
}

func TestReportedName(t *testing.T) {
	s := func(v float64, kv ...string) *pb.Series {
		out := &pb.Series{Metric: DisplayNameMetric, TimestampsMs: []int64{1}, Values: []float64{v}}
		for i := 0; i < len(kv); i += 2 {
			out.Labels = append(out.Labels, &pb.Label{Name: kv[i], Value: kv[i+1]})
		}
		return out
	}
	for what, c := range map[string]struct {
		s    *pb.Series
		name string
		ok   bool
	}{
		"a name":            {s(1, "name", "Check Bertha"), "Check Bertha", true},
		"no name":           {s(0), "", true},
		"1 without a label": {s(1), "", false},
		"0 with a name":     {s(0, "name", "Check Bertha"), "", false},
		"another label":     {s(1, "title", "Check Bertha"), "", false},
		"an extra label":    {s(1, "name", "Check Bertha", "x", "y"), "", false},
		"a bad name":        {s(1, "name", "a\nb"), "", false},
		"an empty name":     {s(1, "name", ""), "", false},
		"no sample":         {&pb.Series{Metric: DisplayNameMetric}, "", false},
	} {
		if name, ok := ReportedName(c.s); name != c.name || ok != c.ok {
			t.Errorf("%s: got %q %v, want %q %v", what, name, ok, c.name, c.ok)
		}
	}
}
