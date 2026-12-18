package agent

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/collect"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire"
)

// DefaultNameFile is where the agent looks for the server's name. Whatever sets up the server writes it.
const DefaultNameFile = "/etc/watchtower/display-name"

const (
	// nameCheck is just under a minute, so a change is read within one at any usual interval.
	nameCheck  = 50 * time.Second
	nameResend = 10 * time.Minute
)

// NameFile reports the name in a file as the server's: at the start, when it changes, and every 10
// minutes. An empty or missing file means no name, and so does a bad one. One that can't be read keeps
// the name last read.
type NameFile struct {
	Path   string
	Logger *slog.Logger

	checked, sent time.Time
	known         bool // whether name holds an answer, "" included
	name          string
	problem       string // the last problem logged
}

// Samples is what to report at a time: nothing unless there is something new or the last report is old.
func (f *NameFile) Samples(at time.Time) []collect.Sample {
	if !f.checked.IsZero() && at.Sub(f.checked) < nameCheck {
		return nil
	}
	f.checked = at
	name, problem, err := f.read()
	if err != nil {
		problem = err.Error()
	}
	if problem != f.problem {
		f.problem = problem
		if problem != "" {
			f.Logger.Warn("the server's name", "file", f.Path, "problem", problem)
		}
	}
	changed := false
	if err == nil {
		changed = !f.known || name != f.name
		f.name, f.known = name, true
	}
	if !f.known || (!changed && at.Sub(f.sent) < nameResend) {
		return nil
	}
	f.sent = at
	s := collect.Sample{Metric: wire.DisplayNameMetric, Kind: collect.Gauge}
	if f.name != "" {
		s.Value, s.Labels = 1, []collect.Label{{Name: "name", Value: f.name}}
	}
	return []collect.Sample{s}
}

// read is the file's name, "" for none. A bad one is none, with the problem, which never holds the file's
// text; err means the file couldn't be read.
func (f *NameFile) read() (name, problem string, err error) {
	info, err := os.Stat(f.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", "", nil
	} else if err != nil {
		return "", "", err
	}
	// Opening a pipe would wait for a writer and stop collection.
	if !info.Mode().IsRegular() {
		return "", "", errors.New("not a regular file")
	}
	file, err := os.Open(f.Path)
	if err != nil {
		return "", "", err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 257))
	if err != nil {
		return "", "", err
	}
	if len(data) > 256 {
		return "", "the file is over 256 bytes", nil
	}
	name = strings.TrimSpace(string(data))
	if name == "" {
		return "", "", nil
	}
	if err := wire.CheckDisplayName(name); err != nil {
		return "", fmt.Sprintf("the name %v, so none is reported", err), nil
	}
	return name, "", nil
}
