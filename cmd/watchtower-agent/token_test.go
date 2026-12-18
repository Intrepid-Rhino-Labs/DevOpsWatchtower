package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTheTokenFileWinsOverTheEnvironment(t *testing.T) {
	f := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(f, []byte("wtt_file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := pushToken(f, func(string) string { return "wtt_env" })
	if err != nil || got != "wtt_file" {
		t.Errorf("got %q, %v", got, err)
	}
}

func TestWithoutAFileTheEnvironmentToken(t *testing.T) {
	got, err := pushToken(filepath.Join(t.TempDir(), "none"), func(k string) string {
		if k == "WATCHTOWER_TOKEN" {
			return " wtt_env\n"
		}
		return ""
	})
	if err != nil || got != "wtt_env" {
		t.Errorf("got %q, %v", got, err)
	}
}

func TestNoTokenAtAll(t *testing.T) {
	if _, err := pushToken(filepath.Join(t.TempDir(), "none"), func(string) string { return "" }); err == nil {
		t.Error("ran with no token")
	}
}
