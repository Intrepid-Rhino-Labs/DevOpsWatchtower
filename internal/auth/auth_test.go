package auth

import (
	"errors"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/mail"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/mail/mailtest"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newService(t *testing.T) (*Service, *mailtest.Server, *clock) {
	t.Helper()
	db, err := OpenDB(filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	smtp, err := mailtest.Start("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { smtp.Close() })
	c := &clock{time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)}
	return &Service{DB: db, BaseURL: "https://wt.example", Mail: mail.SMTP{Addr: smtp.Addr(), From: "wt@example.com"}, Now: c.now}, smtp, c
}

var linkRE = regexp.MustCompile(`https://wt\.example/auth/link\?token=(\S+)`)

func lastLinkTo(t *testing.T, smtp *mailtest.Server, to string) string {
	t.Helper()
	msgs := smtp.Messages()
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].To == to {
			if m := linkRE.FindStringSubmatch(msgs[i].Data); m != nil {
				return m[1]
			}
		}
	}
	t.Fatalf("no link mailed to %s (%d messages)", to, len(msgs))
	return ""
}

func TestInviteByEmailCreatesThePersonOnce(t *testing.T) {
	s, smtp, _ := newService(t)
	if _, err := s.Invite("admin@example.com", "Ana@Example.com", Viewer, true); err != nil {
		t.Fatal(err)
	}
	token := lastLinkTo(t, smtp, "ana@example.com")
	p, err := s.ConsumeLink(token)
	if err != nil {
		t.Fatal(err)
	}
	if p.Email != "ana@example.com" || p.Role != Viewer || len(p.Handle) != 64 {
		t.Errorf("person = %+v", p)
	}
	if _, err := s.ConsumeLink(token); !errors.Is(err, ErrInvalid) {
		t.Errorf("second use: %v, want ErrInvalid", err)
	}
}

func TestLinksExpireAfter15Minutes(t *testing.T) {
	s, _, c := newService(t)
	link, err := s.Invite("host", "bo@example.com", Admin, false)
	if err != nil {
		t.Fatal(err)
	}
	c.t = c.t.Add(LinkTTL + time.Second)
	if _, err := s.ConsumeLink(strings.SplitN(link, "token=", 2)[1]); !errors.Is(err, ErrInvalid) {
		t.Errorf("expired link: %v", err)
	}
}

func TestSignInLinkOnlyForKnownPeople(t *testing.T) {
	s, smtp, _ := newService(t)
	if err := s.RequestSignIn("nobody@example.com"); err != nil {
		t.Fatal(err)
	}
	if n := len(smtp.Messages()); n != 0 {
		t.Fatalf("%d messages for an unknown address", n)
	}
	link, _ := s.Invite("host", "cy@example.com", Admin, false)
	if _, err := s.ConsumeLink(strings.SplitN(link, "token=", 2)[1]); err != nil {
		t.Fatal(err)
	}
	if err := s.RequestSignIn("cy@example.com"); err != nil {
		t.Fatal(err)
	}
	p, err := s.ConsumeLink(lastLinkTo(t, smtp, "cy@example.com"))
	if err != nil || p.Email != "cy@example.com" || p.Role != Admin {
		t.Fatalf("sign-in link: %+v, %v", p, err)
	}
}

func TestSessionSlidesAndExpires(t *testing.T) {
	s, _, c := newService(t)
	link, _ := s.Invite("host", "di@example.com", Viewer, false)
	p, _ := s.ConsumeLink(strings.SplitN(link, "token=", 2)[1])
	token, err := s.NewSession(p)
	if err != nil {
		t.Fatal(err)
	}
	// Used every 20 days, the session lives on; left alone for 30 days, it ends.
	for range 3 {
		c.t = c.t.Add(20 * 24 * time.Hour)
		if _, err := s.Session(token); err != nil {
			t.Fatalf("session after 20 idle days: %v", err)
		}
	}
	c.t = c.t.Add(SessionTTL + time.Second)
	if _, err := s.Session(token); !errors.Is(err, ErrInvalid) {
		t.Errorf("session after 30 idle days: %v", err)
	}
	t2, _ := s.NewSession(p)
	s.EndSession(t2)
	if _, err := s.Session(t2); !errors.Is(err, ErrInvalid) {
		t.Errorf("ended session: %v", err)
	}
}

func TestEnrollmentCodeIsSingleUseAndShortLived(t *testing.T) {
	s, _, c := newService(t)
	code, err := s.CreateEnrollmentCode("admin", "servers")
	if err != nil {
		t.Fatal(err)
	}
	token, err := s.Enroll(strings.ToLower(code), "web-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CheckPush(token, "web-1"); err != nil {
		t.Errorf("enrolled token refused: %v", err)
	}
	if _, err := s.Enroll(code, "web-2"); !errors.Is(err, ErrInvalid) {
		t.Errorf("code reused: %v", err)
	}
	late, _ := s.CreateEnrollmentCode("admin", "servers")
	c.t = c.t.Add(EnrollmentCodeTTL + time.Second)
	if _, err := s.Enroll(late, "web-3"); !errors.Is(err, ErrInvalid) {
		t.Errorf("expired code: %v", err)
	}
}

func TestGroupKeyIsReusableUntilRevokedOrExpired(t *testing.T) {
	s, _, c := newService(t)
	key, k, err := s.CreateGroupKey("admin", "checks", 48*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, src := range []string{"check-1", "check-2"} {
		token, err := s.Enroll(key, src)
		if err != nil {
			t.Fatal(err)
		}
		tok, err := s.CheckPush(token, src)
		if err != nil || tok.Group != "checks" {
			t.Fatalf("%s: %+v %v", src, tok, err)
		}
	}
	if err := s.RevokeGroupKey("admin", k.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Enroll(key, "check-3"); !errors.Is(err, ErrInvalid) {
		t.Errorf("revoked key: %v", err)
	}
	key2, _, _ := s.CreateGroupKey("admin", "checks", time.Hour)
	c.t = c.t.Add(time.Hour + time.Second)
	if _, err := s.Enroll(key2, "check-4"); !errors.Is(err, ErrInvalid) {
		t.Errorf("expired key: %v", err)
	}
}

func TestMinterOnlyMintsComputers(t *testing.T) {
	s, _, clk := newService(t)
	minter, _, err := s.CreateMinterToken("admin", "scheduler")
	if err != nil {
		t.Fatal(err)
	}
	token, expires, err := s.Mint(minter, "task-7f3a", 12*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if want := clk.now().Add(12 * time.Hour); !expires.Equal(want) {
		t.Errorf("expires %v, want %v", expires, want)
	}
	for _, ttl := range []time.Duration{0, -time.Hour, MaxMintTTL + time.Second} {
		if _, _, err := s.Mint(minter, "task-x", ttl); err == nil {
			t.Errorf("ttl %v accepted", ttl)
		}
	}
	tok, err := s.CheckPush(token, "task-7f3a")
	if err != nil || tok.Group != ComputersGroup {
		t.Fatalf("minted token: %+v %v", tok, err)
	}
	if _, _, err := s.Mint(token, "task-other", time.Hour); !errors.Is(err, ErrForbidden) {
		t.Errorf("a source token minted: %v", err)
	}
	if _, err := s.CheckPush(minter, "scheduler"); !errors.Is(err, ErrForbidden) {
		t.Errorf("a minter token pushed: %v", err)
	}

	// Past its expiry the token pushes no more and leaves the token list; the minter is unaffected.
	clk.t = clk.t.Add(12*time.Hour + time.Second)
	if _, err := s.CheckPush(token, "task-7f3a"); !errors.Is(err, ErrInvalid) {
		t.Errorf("an expired minted token pushed: %v", err)
	}
	list, _ := s.Tokens()
	for _, tk := range list {
		if tk.Source == "task-7f3a" {
			t.Errorf("an expired token is still listed: %+v", tk)
		}
	}
	if _, _, err := s.Mint(minter, "task-8", time.Hour); err != nil {
		t.Errorf("the minter stopped working: %v", err)
	}
}

func TestTokenPushesOnlyForItsSourceAndRevocationIsImmediate(t *testing.T) {
	s, _, _ := newService(t)
	code, _ := s.CreateEnrollmentCode("admin", "servers")
	token, _ := s.Enroll(code, "web-1")
	if _, err := s.CheckPush(token, "web-2"); !errors.Is(err, ErrForbidden) {
		t.Errorf("pushed for another source: %v", err)
	}
	tok, err := s.CheckPush(token, "web-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeToken("admin", tok.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CheckPush(token, "web-1"); !errors.Is(err, ErrInvalid) {
		t.Errorf("revoked token: %v", err)
	}
	log, _ := s.AuditLog(20)
	if len(log) == 0 || log[0].Action != "revoke token" {
		t.Errorf("audit = %+v", log)
	}
}

func TestNamesAreChecked(t *testing.T) {
	s, _, _ := newService(t)
	if _, err := s.CreateEnrollmentCode("admin", "Bad Group"); err == nil {
		t.Error("group with a space accepted")
	}
	code, _ := s.CreateEnrollmentCode("admin", "servers")
	if _, err := s.Enroll(code, "../etc"); err == nil {
		t.Error("source ../etc accepted")
	}
}

// join invites email with role and uses the link, as a new person does.
func join(t *testing.T, s *Service, email string, role Role) *Person {
	t.Helper()
	link, err := s.Invite("test", email, role, false)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.ConsumeLink(strings.SplitN(link, "token=", 2)[1])
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestNewAdminsGetAlarmMailAndViewersDoNot(t *testing.T) {
	s, _, _ := newService(t)
	admin, viewer := join(t, s, "a@example.com", Admin), join(t, s, "v@example.com", Viewer)
	if m, err := s.MailChoices(admin); err != nil || m != (Mail{Alarms: true}) {
		t.Errorf("admin: %+v, %v; want alarms only", m, err)
	}
	if m, err := s.MailChoices(viewer); err != nil || m != (Mail{}) {
		t.Errorf("viewer: %+v, %v; want nothing", m, err)
	}
	if err := s.SetMailChoices(viewer, Mail{DeployStart: true, DeployEnd: true}); err != nil {
		t.Fatal(err)
	}
	// Inviting the viewer again as an admin keeps the choices they made.
	join(t, s, "v@example.com", Admin)
	all, err := s.EveryonesMail()
	if err != nil || all["v@example.com"] != (Mail{DeployStart: true, DeployEnd: true}) || all["a@example.com"] != (Mail{Alarms: true}) {
		t.Errorf("everyone: %+v, %v", all, err)
	}
}

// A source keeps its group: a group key, a code, a minter or an app token for another group's source is
// refused until an admin revokes its token. Enrolling again in its own group, as a rebuilt host does,
// replaces its token, so whatever held the old one stops pushing as it.
func TestASourceKeepsItsGroupAndEnrollingAgainReplacesItsToken(t *testing.T) {
	s, _, _ := newService(t)
	hosts, _, err := s.CreateGroupKey("admin", "hosts", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	checks, _, err := s.CreateGroupKey("admin", "checks", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.Enroll(hosts, "web-1")
	if err != nil {
		t.Fatal(err)
	}

	// Another group's key, a code for another group, a minter and an app token cannot take web-1.
	if _, err := s.Enroll(checks, "web-1"); !errors.Is(err, ErrSourceTaken) {
		t.Errorf("a checks key took web-1: %v", err)
	}
	code, _ := s.CreateEnrollmentCode("admin", "checks")
	if _, err := s.Enroll(code, "web-1"); !errors.Is(err, ErrSourceTaken) {
		t.Errorf("a checks code took web-1: %v", err)
	}
	if _, err := s.Enroll(code, "check-9"); err != nil {
		t.Errorf("the refused code was spent: %v", err)
	}
	minter, _, _ := s.CreateMinterToken("admin", "scheduler")
	if _, _, err := s.Mint(minter, "web-1", time.Hour); !errors.Is(err, ErrSourceTaken) {
		t.Errorf("a minter took web-1: %v", err)
	}
	if _, err := s.CreateAppToken("admin", "web-1"); !errors.Is(err, ErrSourceTaken) {
		t.Errorf("an app token took web-1: %v", err)
	}
	if g, _ := s.SourceGroups(); g["web-1"] != "hosts" {
		t.Errorf("web-1 moved to %q", g["web-1"])
	}
	if _, err := s.CheckPush(first, "web-1"); err != nil {
		t.Errorf("a refused claim cut web-1 off: %v", err)
	}

	// The same group's key enrolls it again, and the old token stops working.
	second, err := s.Enroll(hosts, "web-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CheckPush(second, "web-1"); err != nil {
		t.Errorf("the new token: %v", err)
	}
	if _, err := s.CheckPush(first, "web-1"); !errors.Is(err, ErrInvalid) {
		t.Errorf("the replaced token still pushes: %v", err)
	}

	// An admin frees it by revoking its token; then another group may have it.
	toks, err := s.Tokens()
	if err != nil {
		t.Fatal(err)
	}
	for _, tk := range toks {
		if tk.Source == "web-1" && !tk.Revoked {
			if err := s.RevokeToken("admin", tk.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := s.Enroll(checks, "web-1"); err != nil {
		t.Errorf("after an admin revoked it: %v", err)
	}
	if g, _ := s.SourceGroups(); g["web-1"] != "checks" {
		t.Errorf("web-1 is in %q", g["web-1"])
	}
}
