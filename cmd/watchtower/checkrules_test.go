package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestMain lets a test run the real command: with WATCHTOWER_TEST_MAIN set, the test binary is watchtower.
func TestMain(m *testing.M) {
	if os.Getenv("WATCHTOWER_TEST_MAIN") != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

// A host's rules script decides by the exit status: 0 accepted, 1 refused, and 2, from a release without
// --check-rules, cannot check. The check must not start a collector or leave anything behind.
func TestCheckRulesExitsByVerdictAndStartsNothing(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	good := "notify: [ops@example.com]\nprobes:\n  http:\n    - {name: site, url: \"http://127.0.0.1:1/\"}\n" +
		"rules:\n  - {name: silent, kind: absence, after: 3m}\n  - {name: site-down, kind: probe, probe: site}\nimports:\n  ecs: {region: us-east-1}\n"
	for name, c := range map[string]struct {
		file   string // "" passes an empty path, "missing" a file that is not there
		exit   int
		output string
	}{
		"accepted":   {good, 0, "ok: 2 rules, 1 check"},
		"refused":    {"rules:\n  - {name: a, kind: probe, probe: p, groups: [x]}\n", 1, `rule "a"`},
		"not yaml":   {"rules: [unclosed\n", 1, "rules:"},
		"no file":    {"missing", 1, "no such file"},
		"empty path": {"", 1, "no such file"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := ""
			if c.file != "" {
				path = filepath.Join(t.TempDir(), "rules.yaml")
				if c.file != "missing" {
					if err := os.WriteFile(path, []byte(c.file), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			cmd := exec.CommandContext(t.Context(), exe, "--check-rules", path)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "WATCHTOWER_TEST_MAIN=1")
			out, err := cmd.CombinedOutput()
			code := 0
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code = ee.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if code != c.exit || !strings.Contains(string(out), c.output) {
				t.Errorf("exit %d, want %d; output %q, want it to contain %q", code, c.exit, out, c.output)
			}
			if left, _ := os.ReadDir(dir); len(left) != 0 {
				t.Errorf("the check left %v behind", left)
			}
		})
	}
}
