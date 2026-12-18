package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
)

// stdout runs f and returns what it printed.
func stdout(t *testing.T, f func() error) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	ferr := f()
	os.Stdout = old
	w.Close()
	out, _ := io.ReadAll(r)
	if ferr != nil {
		t.Fatal(ferr)
	}
	return strings.TrimSpace(string(out))
}

func TestAdminAppTokenPushesForItsAppOnly(t *testing.T) {
	c := config{dataDir: t.TempDir(), origin: "https://watch.example.com"}
	token := stdout(t, func() error { return admin(c, []string{"app-token", "agents-api"}) })
	if token == "" || strings.ContainsAny(token, " \n") {
		t.Fatalf("printed %q, want one token", token)
	}
	db, err := auth.OpenDB(filepath.Join(c.dataDir, "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := &auth.Service{DB: db, BaseURL: c.origin}
	if _, err := svc.CheckPush(token, "agents-api"); err != nil {
		t.Errorf("the app token may not push as its own app: %v", err)
	}
	if _, err := svc.CheckPush(token, "other-app"); !errors.Is(err, auth.ErrForbidden) {
		t.Errorf("the app token may push as another source: %v", err)
	}
}

func TestAdminDeployTokenPrintsOnlyATokenThatCannotPush(t *testing.T) {
	c := config{dataDir: t.TempDir(), origin: "https://watch.example.com"}
	token := stdout(t, func() error { return admin(c, []string{"deploy-token", "devopsfoundry"}) })
	if !strings.HasPrefix(token, "wtd_") || strings.ContainsAny(token, " \n") {
		t.Fatalf("printed %q, want one wtd_ token", token)
	}
	db, err := auth.OpenDB(filepath.Join(c.dataDir, "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := &auth.Service{DB: db, BaseURL: c.origin}
	if d, err := svc.CheckDeployToken(token); err != nil || d.Name != "devopsfoundry" {
		t.Errorf("deploy token: %+v, %v", d, err)
	}
	if _, err := svc.PushToken(token); err == nil {
		t.Error("a deploy token passed PushToken")
	}
	if _, err := svc.CheckPush(token, "devopsfoundry"); err == nil {
		t.Error("a deploy token passed CheckPush")
	}
	tokens, _ := svc.Tokens()
	if len(tokens) != 1 || tokens[0].Kind != "deploy" || tokens[0].Source != "devopsfoundry" {
		t.Fatalf("tokens = %+v", tokens)
	}
	if err := svc.RevokeToken("test", tokens[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CheckDeployToken(token); !errors.Is(err, auth.ErrInvalid) {
		t.Errorf("revoked deploy token: %v", err)
	}
}

func TestAdminReadTokenTakesScopesAndTargets(t *testing.T) {
	c := config{dataDir: t.TempDir(), origin: "https://watch.example.com"}
	plain := stdout(t, func() error { return admin(c, []string{"read-token", "coverage"}) })
	scoped := stdout(t, func() error {
		return admin(c, []string{"read-token", "computers", "--scopes", "deployments", "--targets", "agents-api, agents-web"})
	})
	if err := admin(c, []string{"read-token", "bad", "--targets", "agents-api"}); err == nil {
		t.Error("targets without the deployments scope were taken")
	}
	grouped := stdout(t, func() error {
		return admin(c, []string{"read-token", "nest", "--scopes", "history,alarms", "--groups", "hosts, web"})
	})
	if err := admin(c, []string{"read-token", "bad", "--groups", "computers"}); err == nil {
		t.Error("the computers group was taken")
	}
	db, err := auth.OpenDB(filepath.Join(c.dataDir, "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := &auth.Service{DB: db, BaseURL: c.origin}
	p, err := svc.CheckReadToken(plain)
	if err != nil || !p.May(auth.ReadSources) || p.May(auth.ReadDeployments) {
		t.Errorf("plain read token = %+v, %v", p, err)
	}
	s, err := svc.CheckReadToken(scoped)
	if err != nil || s.May(auth.ReadSources) || !s.MayTarget("agents-api") || !s.MayTarget("agents-web") || s.MayTarget("other") {
		t.Errorf("scoped read token = %+v, %v", s, err)
	}
	g, err := svc.CheckReadToken(grouped)
	if err != nil || !g.May(auth.ReadAlarms) || !g.MayGroup("hosts") || !g.MayGroup("web") || g.MayGroup("other") || g.MayGroup("") || !p.MayGroup("other") {
		t.Errorf("grouped read token = %+v, %v", g, err)
	}
}

func TestAdminDeployHookAddsListsAndDeletes(t *testing.T) {
	c := config{dataDir: t.TempDir(), origin: "https://watch.example.com"}
	if err := admin(c, []string{"deploy-hook", "agents-api", "--url", "http://10.0.0.5/hook"}); err == nil {
		t.Fatal("a plain http hook without --allow-http was added")
	}
	out := stdout(t, func() error {
		return admin(c, []string{"deploy-hook", "agents-api", "--url", "https://app.example.com/hook", "--timeout", "45s", "--on-timeout", "hold"})
	})
	var id, secret string
	if _, err := fmt.Sscanf(out, "hook %s for agents-api\nsecret %s", &id, &secret); err != nil || !strings.HasPrefix(id, "hook_") || !strings.HasPrefix(secret, "whs_") {
		t.Fatalf("printed %q (%v)", out, err)
	}
	list := stdout(t, func() error { return admin(c, []string{"deploy-hooks"}) })
	if list != id+"\tagents-api\thttps://app.example.com/hook\t45s\thold" || strings.Contains(list, secret) {
		t.Fatalf("list printed %q", list)
	}
	if got := stdout(t, func() error { return admin(c, []string{"deploy-hooks", "other"}) }); got != "" {
		t.Errorf("another target's list printed %q", got)
	}
	stdout(t, func() error { return admin(c, []string{"deploy-hook-delete", id}) })
	if got := stdout(t, func() error { return admin(c, []string{"deploy-hooks"}) }); got != "" {
		t.Errorf("after delete, list printed %q", got)
	}
}
