package agent

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire"
)

type nameRig struct {
	t    *testing.T
	f    *NameFile
	at   time.Time
	logs bytes.Buffer
}

func newNameRig(t *testing.T) *nameRig {
	r := &nameRig{t: t, at: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	r.f = &NameFile{Path: filepath.Join(t.TempDir(), "display-name"), Logger: slog.New(slog.NewTextHandler(&r.logs, nil))}
	return r
}

func (r *nameRig) write(s string) {
	r.t.Helper()
	if err := os.WriteFile(r.f.Path, []byte(s), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

// after is what is reported once d more has passed: "nothing", "none" or the name.
func (r *nameRig) after(d time.Duration) string {
	r.t.Helper()
	r.at = r.at.Add(d)
	samples := r.f.Samples(r.at)
	if len(samples) == 0 {
		return "nothing"
	}
	series := ToSeries(samples, r.at)
	if len(series) != 1 || series[0].Metric != wire.DisplayNameMetric {
		r.t.Fatalf("reported %v", series)
	}
	name, ok := wire.ReportedName(series[0])
	if !ok {
		r.t.Fatalf("the collector would refuse %v", series[0])
	}
	if name == "" {
		return "none"
	}
	return name
}

func (r *nameRig) want(d time.Duration, want string) {
	r.t.Helper()
	if got := r.after(d); got != want {
		r.t.Fatalf("after %s reported %q, want %q; logs:\n%s", d, got, want, r.logs.String())
	}
}

func TestNameIsReportedAtStartOnChangeAndEveryTenMinutes(t *testing.T) {
	r := newNameRig(t)
	r.write("Check Bertha\n")
	r.want(0, "Check Bertha")
	for range 9 {
		r.want(time.Minute, "nothing")
	}
	r.want(time.Minute, "Check Bertha")
	r.write("Check Diana")
	r.want(10*time.Second, "nothing")
	r.want(50*time.Second, "Check Diana")
	r.write("")
	r.want(time.Minute, "none")
	r.want(time.Minute, "nothing")
	r.want(9*time.Minute, "none")
	r.write("Check Diana")
	r.want(time.Minute, "Check Diana")
	if err := os.Remove(r.f.Path); err != nil {
		t.Fatal(err)
	}
	r.want(time.Minute, "none")
	if r.logs.Len() > 0 {
		t.Errorf("logged %s", r.logs.String())
	}
}

func TestAMissingNameFileReportsNoneAtStart(t *testing.T) {
	newNameRig(t).want(0, "none")
}

func TestABadNameIsNoneAndLoggedOnceWithoutItsText(t *testing.T) {
	for what, bad := range map[string]string{
		"bad character": "Check <secretish>", "line break": "secretish\nBcc: x", "too long": strings.Repeat("secretish", 5),
		"token": "wtt_secretish", "huge": strings.Repeat("secretish", 10000),
	} {
		r := newNameRig(t)
		r.write("Check Bertha")
		r.want(0, "Check Bertha")
		r.write(bad)
		r.want(time.Minute, "none")
		r.want(time.Minute, "nothing")
		if got := strings.Count(r.logs.String(), "level=WARN"); got != 1 {
			t.Errorf("%s: logged %d times, want once:\n%s", what, got, r.logs.String())
		}
		if strings.Contains(r.logs.String(), "secretish") {
			t.Errorf("%s: the log holds the file's text:\n%s", what, r.logs.String())
		}
	}
}

// A file that can't be read says nothing about the name, so the last one stays. A pipe must not be
// opened: that would wait for a writer and stop collection.
func TestAnUnreadableNameFileKeepsTheLastName(t *testing.T) {
	r := newNameRig(t)
	r.write("Check Bertha")
	r.want(0, "Check Bertha")
	if err := os.Remove(r.f.Path); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(r.f.Path, 0o644); err != nil {
		t.Fatal(err)
	}
	r.want(time.Minute, "nothing")
	r.want(9*time.Minute, "Check Bertha")
	if got := strings.Count(r.logs.String(), "level=WARN"); got != 1 {
		t.Errorf("logged %d times, want once:\n%s", got, r.logs.String())
	}

	fresh := newNameRig(t)
	if err := os.Mkdir(fresh.f.Path, 0o755); err != nil {
		t.Fatal(err)
	}
	fresh.want(0, "nothing")
	fresh.want(time.Hour, "nothing")
}

func TestBatchCarriesTheName(t *testing.T) {
	r := newNameRig(t)
	r.write("Check Bertha")
	got := (&Agent{Name: r.f}).nameSamples(r.at)
	if len(got) != 1 || got[0].Labels[0].Value != "Check Bertha" {
		t.Errorf("a batch's name samples = %v", got)
	}
	if got := (&Agent{}).nameSamples(r.at); got != nil {
		t.Errorf("without a name file: %v", got)
	}
}
