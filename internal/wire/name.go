package wire

import (
	"errors"
	"strings"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

// DisplayNameMetric carries the name a server reports for itself: 1 with the name in the label "name", or
// 0 without labels for no name. The collector keeps the newest and never stores it as a metric.
const DisplayNameMetric = "host.display_name"

// MaxDisplayName is the longest name a server may report, in bytes.
const MaxDisplayName = 40

// CheckDisplayName says why a name a server reports for itself can't be used. Anyone who can push as the
// server chooses it, so it is a label only, in plain ASCII: no control, invisible or right-to-left
// characters, no line breaks for an email, and no look-alike letters from other alphabets.
func CheckDisplayName(name string) error {
	if name == "" || len(name) > MaxDisplayName {
		return errors.New("must be 1 to 40 characters")
	}
	alnum := func(c byte) bool {
		return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
	}
	for i := range len(name) {
		if c := name[i]; !alnum(c) && c != ' ' && c != '.' && c != '_' && c != '-' {
			return errors.New("may hold only letters, digits, spaces, dots, underscores and hyphens")
		}
	}
	switch {
	case !alnum(name[0]) || !alnum(name[len(name)-1]):
		return errors.New("must start and end with a letter or digit")
	case strings.Contains(name, "  "):
		return errors.New("must not have two spaces together")
	case Scrub(name) != "":
		return errors.New("looks like a secret")
	}
	return nil
}

// ReportedName is the name a DisplayNameMetric series reports, "" for none; false when it is not one the
// collector can use.
func ReportedName(s *pb.Series) (string, bool) {
	if len(s.Values) == 0 {
		return "", false
	}
	switch v := s.Values[len(s.Values)-1]; {
	case v == 0 && len(s.Labels) == 0:
		return "", true
	case v == 1 && len(s.Labels) == 1 && s.Labels[0].Name == "name" && CheckDisplayName(s.Labels[0].Value) == nil:
		return s.Labels[0].Value, true
	}
	return "", false
}
