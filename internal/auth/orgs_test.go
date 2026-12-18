package auth

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// orgService is another organization's part of authentication: its own database, the shared people.
func orgService(t *testing.T, home *Service, id int64) *Service {
	t.Helper()
	db, err := OpenDB(filepath.Join(t.TempDir(), "org.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &Service{DB: db, PeopleDB: home.DB, Org: id, BaseURL: home.BaseURL, Mail: home.Mail, Now: home.Now}
}

func TestSignUpMakesAnOrganizationWithItsAdmin(t *testing.T) {
	home, smtp, _ := newService(t)
	admin := join(t, home, "a@example.com", Admin)
	if err := home.SignUp("b@example.com", "  "); !errors.Is(err, ErrOrgName) {
		t.Errorf("blank name: %v", err)
	}
	if err := home.SignUp("b@example.com", "Acme"); err != nil {
		t.Fatal(err)
	}
	p, err := home.ConsumeLink(lastLinkTo(t, smtp, "b@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Org < 2 || p.Role != Admin {
		t.Fatalf("signed up = org %d role %q", p.Org, p.Role)
	}
	if name, _ := home.OrgName(p.Org); name != "Acme" {
		t.Errorf("name = %q", name)
	}
	acme := orgService(t, home, p.Org)
	if m, _ := acme.MailChoices(p); !m.Alarms {
		t.Error("the new admin gets no alarm mail")
	}
	// Each organization lists its own people.
	if people, _ := acme.People(); len(people) != 1 || people[0].Email != "b@example.com" {
		t.Errorf("acme's people = %+v", people)
	}
	if people, _ := home.People(); len(people) != 1 || people[0].Email != "a@example.com" {
		t.Errorf("home's people = %+v", people)
	}
	// The home admin is not a member of Acme.
	if m, _ := acme.Member(admin.ID); m.Role != "" || m.Org != p.Org {
		t.Errorf("home admin in acme = org %d role %q", m.Org, m.Role)
	}
}

func TestSessionsWorkInOneOrganizationAndSwitch(t *testing.T) {
	home, smtp, _ := newService(t)
	a := join(t, home, "a@example.com", Admin)
	org2, err := home.CreateOrg(a, "Second")
	if err != nil {
		t.Fatal(err)
	}
	second := orgService(t, home, org2)
	// Invited to the second as a viewer, a viewer of the home organization stays one there.
	join(t, home, "v@example.com", Viewer)
	if _, err := second.Invite("a@example.com", "v@example.com", Admin, true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(smtp.Messages()[len(smtp.Messages())-1].Data, "Second on DevOpsWatchtower") {
		t.Error("the invite does not name the organization")
	}
	v, err := second.ConsumeLink(lastLinkTo(t, smtp, "v@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	if v.Org != org2 || v.Role != Admin {
		t.Fatalf("after the invite: org %d role %q", v.Org, v.Role)
	}
	cookie, err := home.NewSession(v)
	if err != nil {
		t.Fatal(err)
	}
	if got := home.SessionOrg(cookie); got != org2 {
		t.Errorf("session org = %d", got)
	}
	if err := home.SwitchOrg(cookie, v, 1); err != nil {
		t.Fatal(err)
	}
	s, err := home.Session(cookie)
	if err != nil || s.Org != 1 || s.Role != Viewer {
		t.Fatalf("after switching home: %+v %v", s, err)
	}
	if err := home.SwitchOrg(cookie, v, 99); !errors.Is(err, ErrNotFound) {
		t.Errorf("switch to an organization not theirs: %v", err)
	}
	// Taken out of the second organization, a session working there has no role left.
	home.SwitchOrg(cookie, v, org2)
	if err := second.RemoveMember("a@example.com", "v@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := home.Session(cookie); !errors.Is(err, ErrInvalid) {
		t.Errorf("a removed member's session: %v", err)
	}
	if err := second.RemoveMember("a@example.com", "a@example.com"); !errors.Is(err, ErrLastAdmin) {
		t.Errorf("removing the last admin: %v", err)
	}
	if err := second.SetRole("a@example.com", "a@example.com", Viewer); !errors.Is(err, ErrLastAdmin) {
		t.Errorf("demoting the last admin: %v", err)
	}
	orgs, _ := home.OrgsOf(a.ID)
	if len(orgs) != 2 {
		t.Errorf("a's organizations = %+v", orgs)
	}
	if err := home.DeleteOrgRecord(org2); err != nil {
		t.Fatal(err)
	}
	if orgs, _ := home.OrgsOf(a.ID); len(orgs) != 1 || orgs[0].ID != 1 {
		t.Errorf("after delete: %+v", orgs)
	}
	if home.DeleteOrgRecord(1) == nil {
		t.Error("the home organization was deleted")
	}
	// Series carry an organization's id, so a deleted one's id is never given out again.
	if id, _ := home.CreateOrg(a, "Third"); id <= org2 {
		t.Errorf("a new organization took id %d after %d was deleted", id, org2)
	}
	if d, _ := home.DeletedOrgs(); len(d) != 1 || d[0] != org2 {
		t.Errorf("deleted organizations awaiting series removal = %v", d)
	}
}

func TestSecretsNameTheirOrganization(t *testing.T) {
	home, _, _ := newService(t)
	other := orgService(t, home, 7)
	homeToken, err := home.CreateAppToken("a", "api")
	if err != nil {
		t.Fatal(err)
	}
	token, err := other.CreateAppToken("a", "api")
	if err != nil {
		t.Fatal(err)
	}
	code, _ := other.CreateEnrollmentCode("a", "hosts")
	key, _, _ := other.CreateGroupKey("a", "hosts", time.Hour)
	read, _, _ := other.CreateReadToken("a", "r", nil, nil, nil)
	deploy, _, _ := other.CreateDeployToken("a", "d")
	for _, c := range []string{token, code, strings.ToLower(code), key, read, deploy} {
		if got := OrgOf(c); got != 7 {
			t.Errorf("OrgOf(%q) = %d", c, got)
		}
	}
	for _, c := range []string{homeToken, "wtm_abc", "ABCDE-FGHIJ", "", "wtm_x.y", "wtm_0.y"} {
		if got := OrgOf(c); got != 1 {
			t.Errorf("OrgOf(%q) = %d", c, got)
		}
	}
	// Each organization's token works only there.
	if _, err := home.PushToken(token); err == nil {
		t.Error("org 7's token pushes in the home organization")
	}
	if _, err := other.PushToken(token); err != nil {
		t.Errorf("org 7's token in org 7: %v", err)
	}
}

// Many members changing at once, in transactions that read then write, all succeed: none fails with
// SQLITE_BUSY_SNAPSHOT.
func TestConcurrentMemberChanges(t *testing.T) {
	home, _, _ := newService(t)
	join(t, home, "a@example.com", Admin)
	for i := 0; i < 10; i++ {
		join(t, home, fmt.Sprintf("v%d@example.com", i), Viewer)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for round := 0; round < 4; round++ {
		for i := 0; i < 10; i++ {
			wg.Add(1)
			go func(i, round int) {
				defer wg.Done()
				role := Admin
				if round%2 == 1 {
					role = Viewer
				}
				errs <- home.SetRole("a@example.com", fmt.Sprintf("v%d@example.com", i), role)
			}(i, round)
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("concurrent change: %v", err)
		}
	}
}
