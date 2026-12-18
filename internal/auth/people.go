package auth

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"

	wtmail "github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/mail"
)

type Role string

const (
	Admin  Role = "admin"
	Viewer Role = "viewer"
)

const (
	LinkTTL         = 15 * time.Minute
	SessionTTL      = 30 * 24 * time.Hour
	sessionRenewAge = 24 * time.Hour
)

var (
	ErrInvalid  = errors.New("invalid or expired")
	ErrNotFound = errors.New("not found")
	ErrRole     = errors.New("role must be admin or viewer")
	ErrNoOrg    = errors.New("not a member of any organization")
	ErrOrgName  = errors.New("an organization's name must be 1 to 80 characters")
)

// Person is someone who can sign in. It is also the WebAuthn user. Org is the organization the person is
// working in (a session's, or their last), and Role their role there; Role is empty when they belong to none.
type Person struct {
	ID     int64
	Email  string
	Org    int64
	Role   Role
	Handle []byte
	creds  []webauthn.Credential
}

func (p *Person) WebAuthnID() []byte                         { return p.Handle }
func (p *Person) WebAuthnName() string                       { return p.Email }
func (p *Person) WebAuthnDisplayName() string                { return p.Email }
func (p *Person) WebAuthnCredentials() []webauthn.Credential { return p.creds }

// Service is one organization's part of authentication: its tokens, codes, groups and audit log live in
// DB, the organization's own database. People, passkeys, sessions, sign-in links, organizations and who
// belongs to which live in PeopleDB, shared by every organization; it is DB itself when nil, as for the
// home organization (1), whose database holds both.
type Service struct {
	DB       *sql.DB
	PeopleDB *sql.DB
	// Org is the organization this service serves; 0 means the home organization, 1.
	Org int64
	// BaseURL is where people reach the collector, such as https://watchtower.example.com. Links in email
	// point there.
	BaseURL string
	Mail    wtmail.Sender
	Now     func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) pdb() *sql.DB {
	if s.PeopleDB != nil {
		return s.PeopleDB
	}
	return s.DB
}

// OrgID is the organization this service serves.
func (s *Service) OrgID() int64 {
	if s.Org == 0 {
		return 1
	}
	return s.Org
}

// tag goes at the start of every secret an organization other than the home one makes, after the kind
// prefix ("wtm_7.…"), so a push or an enrollment finds its organization before any lookup. A "." never
// occurs in base64url or an enrollment code, so a home secret, which has no tag, cannot be read as one.
func (s *Service) tag() string {
	if s.OrgID() == 1 {
		return ""
	}
	return strconv.FormatInt(s.OrgID(), 10) + "."
}

// OrgOf is the organization a token, key or enrollment code belongs to, from its tag; 1 when it has none.
func OrgOf(credential string) int64 {
	c := credential
	if len(c) > 4 && strings.HasPrefix(c, "wt") && c[3] == '_' {
		c = c[4:]
	}
	i := strings.IndexByte(c, '.')
	if i <= 0 || i > 12 {
		return 1
	}
	id, err := strconv.ParseInt(c[:i], 10, 64)
	if err != nil || id < 1 {
		return 1
	}
	return id
}

func (s *Service) Audit(actor, action, detail string) {
	s.DB.Exec(`INSERT INTO audit (at, actor, action, detail) VALUES (?, ?, ?, ?)`, s.now().Unix(), actor, action, detail)
}

type AuditEntry struct {
	At     int64  `json:"at"`
	Actor  string `json:"actor"`
	Action string `json:"action"`
	Detail string `json:"detail"`
}

func (s *Service) AuditLog(limit int) ([]AuditEntry, error) {
	rows, err := s.DB.Query(`SELECT at, actor, action, detail FROM audit ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		if err := rows.Scan(&e.At, &e.Actor, &e.Action, &e.Detail); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func normalEmail(email string) (string, error) {
	a, err := mail.ParseAddress(strings.TrimSpace(email))
	if err != nil || a.Name != "" {
		return "", fmt.Errorf("not an email address: %q", email)
	}
	return strings.ToLower(a.Address), nil
}

// Invite makes a one-time link that creates the person on first use, and emails it when send is true.
// The first admin is invited from the host with send false and the link printed.
func (s *Service) Invite(actor, email string, role Role, send bool) (string, error) {
	email, err := normalEmail(email)
	if err != nil {
		return "", err
	}
	if role != Admin && role != Viewer {
		return "", ErrRole
	}
	token, h := secret("wtl_")
	if _, err := s.pdb().Exec(`INSERT INTO email_links (hash, email, purpose, role, created_by, expires, org_id) VALUES (?, ?, 'invite', ?, ?, ?, ?)`,
		h, email, string(role), actor, s.now().Add(LinkTTL).Unix(), s.OrgID()); err != nil {
		return "", err
	}
	link := s.BaseURL + "/auth/link?token=" + token
	s.Audit(actor, "invite", email+" as "+string(role))
	if send {
		where := "DevOpsWatchtower"
		if name, err := s.OrgName(s.OrgID()); err == nil && s.OrgID() != 1 {
			where = name + " on DevOpsWatchtower"
		}
		err = s.Mail.Send(wtmail.Message{To: email, Subject: "Your invite to " + where,
			Body: "You have been invited to " + where + " as " + string(role) + ".\n\nOpen this link within 15 minutes to sign in:\n" + link + "\n"})
	}
	return link, err
}

// RequestSignIn emails a one-time sign-in link to a known person. An unknown address gets nothing, and the
// caller answers the same either way so the form does not reveal who has an account.
func (s *Service) RequestSignIn(email string) error {
	email, err := normalEmail(email)
	if err != nil {
		return err
	}
	var id int64
	if err := s.pdb().QueryRow(`SELECT id FROM people WHERE email = ?`, email).Scan(&id); errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	token, h := secret("wtl_")
	if _, err := s.pdb().Exec(`INSERT INTO email_links (hash, email, purpose, created_by, expires) VALUES (?, ?, 'signin', 'self', ?)`,
		h, email, s.now().Add(LinkTTL).Unix()); err != nil {
		return err
	}
	return s.Mail.Send(wtmail.Message{To: email, Subject: "Sign in to DevOpsWatchtower",
		Body: "Open this link within 15 minutes to sign in:\n" + s.BaseURL + "/auth/link?token=" + token + "\n\nIf you did not ask for it, ignore this email.\n"})
}

// ConsumeLink uses a link once. An invite creates the person if new and makes them a member of the
// organization it is for, or changes the role of one who is; a sign-up link (organization 0) makes a new
// organization with them as its admin. The person comes back working in that organization; a sign-in
// link leaves them in their last one.
func (s *Service) ConsumeLink(token string) (*Person, error) {
	tx, err := s.pdb().Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var email, purpose string
	var role, orgName sql.NullString
	var org int64
	res, err := tx.Exec(`UPDATE email_links SET used = 1 WHERE hash = ? AND used = 0 AND expires > ?`, hash(token), s.now().Unix())
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, ErrInvalid
	}
	if err := tx.QueryRow(`SELECT email, purpose, role, org_id, org_name FROM email_links WHERE hash = ?`, hash(token)).Scan(&email, &purpose, &role, &org, &orgName); err != nil {
		return nil, err
	}
	now := s.now().Unix()
	if purpose == "invite" {
		handle := make([]byte, 64)
		rand.Read(handle)
		if _, err := tx.Exec(`INSERT INTO people (email, role, handle, created) VALUES (?, 'viewer', ?, ?) ON CONFLICT(email) DO NOTHING`,
			email, handle, now); err != nil {
			return nil, err
		}
		var personID int64
		if err := tx.QueryRow(`SELECT id FROM people WHERE email = ?`, email).Scan(&personID); err != nil {
			return nil, err
		}
		if org == 0 {
			r, err := tx.Exec(`INSERT INTO orgs (name, created, created_by) VALUES (?, ?, ?)`, orgName.String, now, email)
			if err != nil {
				return nil, err
			}
			if org, err = r.LastInsertId(); err != nil {
				return nil, err
			}
		}
		// A new admin gets alarm mail until they turn it off; a new viewer does not. A member invited again
		// keeps their own choices and takes the new role.
		if _, err := tx.Exec(`INSERT INTO members (org_id, person_id, role, notify_alarms, created) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(org_id, person_id) DO UPDATE SET role = excluded.role`, org, personID, role.String, role.String == string(Admin), now); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`UPDATE people SET last_org = ? WHERE id = ?`, org, personID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.Audit(email, "sign in", "email link ("+purpose+")")
	return s.PersonByEmail(email)
}

// SignUp makes a link that, opened, creates an organization named name with email as its admin, and mails
// it. Anyone may ask for one when the collector allows sign-up; the address proves itself by opening it.
func (s *Service) SignUp(email, name string) error {
	email, err := normalEmail(email)
	if err != nil {
		return err
	}
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 80 {
		return ErrOrgName
	}
	token, h := secret("wtl_")
	if _, err := s.pdb().Exec(`INSERT INTO email_links (hash, email, purpose, role, created_by, expires, org_id, org_name) VALUES (?, ?, 'invite', 'admin', 'sign-up', ?, 0, ?)`,
		h, email, s.now().Add(LinkTTL).Unix(), name); err != nil {
		return err
	}
	return s.Mail.Send(wtmail.Message{To: email, Subject: "Finish setting up " + name + " on DevOpsWatchtower",
		Body: "Open this link within 15 minutes to create " + name + " and sign in:\n" + s.BaseURL + "/auth/link?token=" + token + "\n\nIf you did not ask for it, ignore this email.\n"})
}

// scanPerson reads a person and the role they have in org; org 0 means the organization they last worked
// in, or else the first they belong to. Asked for an organization they do not belong to, the person comes
// back in it with no role.
func (s *Service) scanPerson(row *sql.Row, org int64) (*Person, error) {
	var p Person
	var last int64
	if err := row.Scan(&p.ID, &p.Email, &p.Handle, &last); errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	want := org
	if want == 0 {
		want = last
	}
	var role string
	err := s.pdb().QueryRow(`SELECT role FROM members WHERE org_id = ? AND person_id = ?`, want, p.ID).Scan(&role)
	switch {
	case err == nil:
		p.Org, p.Role = want, Role(role)
	case !errors.Is(err, sql.ErrNoRows):
		return nil, err
	case org != 0:
		p.Org = org
	default:
		err := s.pdb().QueryRow(`SELECT org_id, role FROM members WHERE person_id = ? ORDER BY org_id LIMIT 1`, p.ID).Scan(&p.Org, &role)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		p.Role = Role(role)
	}
	rows, err := s.pdb().Query(`SELECT credential FROM passkeys WHERE person_id = ?`, p.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var c webauthn.Credential
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			return nil, err
		}
		p.creds = append(p.creds, c)
	}
	return &p, rows.Err()
}

const personColumns = `SELECT id, email, handle, last_org FROM people`

// PersonByEmail, PersonByHandle and PersonByID find a person working in their last organization.
func (s *Service) PersonByEmail(email string) (*Person, error) {
	return s.scanPerson(s.pdb().QueryRow(personColumns+` WHERE email = ?`, strings.ToLower(email)), 0)
}

func (s *Service) PersonByHandle(handle []byte) (*Person, error) {
	return s.scanPerson(s.pdb().QueryRow(personColumns+` WHERE handle = ?`, handle), 0)
}

func (s *Service) PersonByID(id int64) (*Person, error) {
	return s.scanPerson(s.pdb().QueryRow(personColumns+` WHERE id = ?`, id), 0)
}

// Member finds a person with their role in this service's organization; Role is empty when they do not
// belong to it.
func (s *Service) Member(id int64) (*Person, error) {
	return s.scanPerson(s.pdb().QueryRow(personColumns+` WHERE id = ?`, id), s.OrgID())
}

type PersonInfo struct {
	Email    string `json:"email"`
	Role     Role   `json:"role"`
	Passkeys int    `json:"passkeys"`
}

func (s *Service) People() ([]PersonInfo, error) {
	rows, err := s.pdb().Query(`SELECT p.email, m.role, (SELECT count(*) FROM passkeys k WHERE k.person_id = p.id)
		FROM members m JOIN people p ON p.id = m.person_id WHERE m.org_id = ? ORDER BY p.email`, s.OrgID())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PersonInfo
	for rows.Next() {
		var p PersonInfo
		if err := rows.Scan(&p.Email, &p.Role, &p.Passkeys); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SavePasskey stores a credential from a finished registration, or updates its sign count after a login.
func (s *Service) SavePasskey(p *Person, c *webauthn.Credential) error {
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	now := s.now().Unix()
	_, err = s.pdb().Exec(`INSERT INTO passkeys (id, person_id, credential, created, last_used) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET credential = excluded.credential, last_used = excluded.last_used`, c.ID, p.ID, string(data), now, now)
	return err
}

// NewSession starts a session in the organization the person is working in, and returns the cookie value.
func (s *Service) NewSession(p *Person) (string, error) {
	if p.Org == 0 {
		return "", ErrNoOrg
	}
	token, h := secret("wts_")
	now := s.now()
	_, err := s.pdb().Exec(`INSERT INTO sessions (hash, person_id, created, expires, org_id) VALUES (?, ?, ?, ?, ?)`,
		h, p.ID, now.Unix(), now.Add(SessionTTL).Unix(), p.Org)
	return token, err
}

// Session returns the person a session cookie belongs to, working in the session's organization, and
// slides its expiry forward at most daily. A person no longer in that organization has no role there.
func (s *Service) Session(token string) (*Person, error) {
	var personID, expires, org int64
	now := s.now()
	err := s.pdb().QueryRow(`SELECT person_id, expires, org_id FROM sessions WHERE hash = ? AND expires > ?`, hash(token), now.Unix()).Scan(&personID, &expires, &org)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrInvalid
	} else if err != nil {
		return nil, err
	}
	if renewed := now.Add(SessionTTL).Unix(); renewed-expires > int64(sessionRenewAge.Seconds()) {
		s.pdb().Exec(`UPDATE sessions SET expires = ? WHERE hash = ?`, renewed, hash(token))
	}
	return s.scanPerson(s.pdb().QueryRow(personColumns+` WHERE id = ?`, personID), org)
}

// SessionOrg is the organization a session cookie works in, without reading the person; 0 when the
// cookie is not a live session.
func (s *Service) SessionOrg(token string) int64 {
	var org int64
	s.pdb().QueryRow(`SELECT org_id FROM sessions WHERE hash = ? AND expires > ?`, hash(token), s.now().Unix()).Scan(&org)
	return org
}

// SwitchOrg moves a session to another organization the person belongs to, and remembers it as theirs.
func (s *Service) SwitchOrg(token string, p *Person, org int64) error {
	var n int
	if err := s.pdb().QueryRow(`SELECT count(*) FROM members WHERE org_id = ? AND person_id = ?`, org, p.ID).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	if _, err := s.pdb().Exec(`UPDATE sessions SET org_id = ? WHERE hash = ? AND person_id = ?`, org, hash(token), p.ID); err != nil {
		return err
	}
	_, err := s.pdb().Exec(`UPDATE people SET last_org = ? WHERE id = ?`, org, p.ID)
	return err
}

func (s *Service) EndSession(token string) error {
	_, err := s.pdb().Exec(`DELETE FROM sessions WHERE hash = ?`, hash(token))
	return err
}

// Mail is the kinds of email a person or a notify-list entry receives.
type Mail struct {
	Alarms      bool `json:"alarms"`
	DeployStart bool `json:"deploy_start"`
	DeployEnd   bool `json:"deploy_end"`
}

// MailChoices returns a person's own choices of email.
func (s *Service) MailChoices(p *Person) (Mail, error) {
	var m Mail
	err := s.pdb().QueryRow(`SELECT notify_alarms, notify_deploy_start, notify_deploy_end FROM members WHERE org_id = ? AND person_id = ?`, s.OrgID(), p.ID).
		Scan(&m.Alarms, &m.DeployStart, &m.DeployEnd)
	if errors.Is(err, sql.ErrNoRows) {
		return Mail{}, ErrNotFound
	}
	return m, err
}

// SetMailChoices saves a person's own choices of email, and audits the change.
func (s *Service) SetMailChoices(p *Person, m Mail) error {
	if _, err := s.pdb().Exec(`UPDATE members SET notify_alarms = ?, notify_deploy_start = ?, notify_deploy_end = ? WHERE org_id = ? AND person_id = ?`,
		m.Alarms, m.DeployStart, m.DeployEnd, s.OrgID(), p.ID); err != nil {
		return err
	}
	s.Audit(p.Email, "email choices", fmt.Sprintf("alarms %t, deployment started %t, deployment finished %t", m.Alarms, m.DeployStart, m.DeployEnd))
	return nil
}

// EveryonesMail maps each person's address to their choices of email.
func (s *Service) EveryonesMail() (map[string]Mail, error) {
	rows, err := s.pdb().Query(`SELECT p.email, m.notify_alarms, m.notify_deploy_start, m.notify_deploy_end
		FROM members m JOIN people p ON p.id = m.person_id WHERE m.org_id = ?`, s.OrgID())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Mail{}
	for rows.Next() {
		var email string
		var m Mail
		if err := rows.Scan(&email, &m.Alarms, &m.DeployStart, &m.DeployEnd); err != nil {
			return nil, err
		}
		out[email] = m
	}
	return out, rows.Err()
}
