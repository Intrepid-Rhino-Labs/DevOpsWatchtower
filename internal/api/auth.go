package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
)

const (
	sessionCookie  = "wt_session"
	ceremonyCookie = "wt_ceremony"
	ceremonyTTL    = 5 * time.Minute
)

type ctxKey struct{}

// readKey holds the read token readableAs let a request through with.
type readKey struct{}

// person returns the signed-in person a session middleware put on the request.
func person(r *http.Request) *auth.Person {
	p, _ := r.Context().Value(ctxKey{}).(*auth.Person)
	return p
}

// readToken returns the read token a request came with, or nil for a signed-in person.
func readToken(r *http.Request) *auth.ReadToken {
	t, _ := r.Context().Value(readKey{}).(*auth.ReadToken)
	return t
}

// groupLimited returns the read token a request came with when that token is kept to some groups, or nil.
func groupLimited(r *http.Request) *auth.ReadToken {
	if t := readToken(r); t != nil && len(t.Groups) > 0 {
		return t
	}
	return nil
}

// maySource says whether the request may read source: always for a signed-in person and a read token
// kept to no group, and for one kept to groups only when source is in one of them.
func (s *Server) maySource(r *http.Request, source string) bool { return s.sourceFilter(r)(source) }

// sourceFilter is maySource for many sources, reading the groups once.
func (s *Server) sourceFilter(r *http.Request) func(source string) bool {
	t := groupLimited(r)
	if t == nil {
		return func(string) bool { return true }
	}
	groups, err := s.Auth.SourceGroups()
	if err != nil {
		s.logger().Error("source groups", "err", err)
		return func(string) bool { return false }
	}
	return func(source string) bool { return t.MayGroup(groups[source]) }
}

// NewWebAuthn configures passkeys for the collector's public origin, such as https://watchtower.example.com.
func NewWebAuthn(origin string) (*webauthn.WebAuthn, error) {
	host := strings.TrimPrefix(strings.TrimPrefix(origin, "https://"), "http://")
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return webauthn.New(&webauthn.Config{RPID: host, RPDisplayName: "DevOpsWatchtower", RPOrigins: []string{origin}})
}

// NewWebAuthnFor configures passkeys for one organization's address under the collector's own name: the
// relying party is the collector's own host, which the address is a subdomain of, and the address is the
// origin a ceremony comes from.
func NewWebAuthnFor(collectorOrigin, address string) (*webauthn.WebAuthn, error) {
	host := strings.TrimPrefix(strings.TrimPrefix(collectorOrigin, "https://"), "http://")
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return webauthn.New(&webauthn.Config{RPID: host, RPDisplayName: "DevOpsWatchtower", RPOrigins: []string{address}})
}

// ceremonies hold WebAuthn challenges between the begin and finish requests.
type ceremonies struct {
	mu   sync.Mutex
	data map[string]ceremony
}

type ceremony struct {
	session *webauthn.SessionData
	expires time.Time
}

func (c *ceremonies) put(d *webauthn.SessionData) string {
	var b [16]byte
	rand.Read(b[:])
	id := hex.EncodeToString(b[:])
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.data == nil {
		c.data = map[string]ceremony{}
	}
	now := time.Now()
	for k, v := range c.data {
		if now.After(v.expires) {
			delete(c.data, k)
		}
	}
	c.data[id] = ceremony{session: d, expires: now.Add(ceremonyTTL)}
	return id
}

func (c *ceremonies) take(id string) (*webauthn.SessionData, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.data[id]
	delete(c.data, id)
	if !ok || time.Now().After(v.expires) {
		return nil, false
	}
	return v.session, true
}

// limiter allows a burst of requests per client address per minute, for sign-in and enrollment.
type limiter struct {
	mu     sync.Mutex
	perMin int
	seen   map[string][]time.Time
}

func (l *limiter) allow(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seen == nil {
		l.seen = map[string][]time.Time{}
	}
	now := time.Now()
	recent := l.seen[host][:0]
	for _, t := range l.seen[host] {
		if now.Sub(t) < time.Minute {
			recent = append(recent, t)
		}
	}
	if len(recent) >= l.perMin {
		l.seen[host] = recent
		return false
	}
	l.seen[host] = append(recent, now)
	return true
}

// machineLimited is limited's counterpart for enrollment and minting, with its own, larger allowance: a
// fleet booting behind one address enrolls many hosts at once, and must not use up people's sign-ins.
func (s *Server) machineLimited(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.machineLimit.allow(r.RemoteAddr) {
			http.Error(w, "too many requests; wait a minute", http.StatusTooManyRequests)
			return
		}
		h(w, r)
	}
}

func (s *Server) limited(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.limit.allow(r.RemoteAddr) {
			http.Error(w, "too many requests; wait a minute", http.StatusTooManyRequests)
			return
		}
		h(w, r)
	}
}

// sameOrigin refuses a state-changing request whose Origin is not the collector's, so another site cannot
// act with a signed-in person's cookie.
func (s *Server) sameOrigin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		origin := s.Origin
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("Origin") != origin {
			http.Error(w, "cross-origin request refused", http.StatusForbidden)
			return
		}
		h(w, r)
	}
}

// signedIn requires a session, and admin when admin is true.
func (s *Server) signedIn(admin bool, h http.HandlerFunc) http.HandlerFunc {
	return s.sameOrigin(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(sessionCookie)
		if err != nil {
			http.Error(w, "sign in first", http.StatusUnauthorized)
			return
		}
		p, err := s.Auth.Session(c.Value)
		if err == nil && s.HostMode {
			// The address picks the organization; the session is the person's, here as a member or not at all.
			if m, merr := s.Auth.Member(p.ID); merr == nil {
				p.Org, p.Role = m.Org, m.Role
			}
		}
		// A session works in one organization, and this server serves one: the router sends each request to
		// its session's (or its address's), so a mismatch is a request this server must not answer.
		if err != nil || p.Org != s.Auth.OrgID() || p.Role == "" {
			http.Error(w, "sign in first", http.StatusUnauthorized)
			return
		}
		if admin && p.Role != auth.Admin {
			http.Error(w, "admins only", http.StatusForbidden)
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, p)))
	})
}

// readable lets a read token (Authorization: Bearer wtr_...) that may read sources through as well as a
// signed-in person. Only the read-only listings of sources use it.
func (s *Server) readable(h http.HandlerFunc) http.HandlerFunc {
	return s.readableAs(auth.ReadSources, h)
}

// readableAs lets a read token holding scope through as well as a signed-in person, with the token on the
// request for the handler to keep to its groups. The handlers behind it only read, and do not look for a
// person.
func (s *Server) readableAs(scope string, h http.HandlerFunc) http.HandlerFunc {
	session := s.signedIn(false, h)
	return func(w http.ResponseWriter, r *http.Request) {
		b := bearer(r)
		if b == "" {
			session(w, r)
			return
		}
		t, err := s.Auth.CheckReadToken(b)
		if err != nil {
			http.Error(w, "read token unknown or revoked", http.StatusUnauthorized)
			return
		}
		if !t.May(scope) {
			http.Error(w, "this read token may not read "+scope, http.StatusForbidden)
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), readKey{}, &t)))
	}
}

// ofSource answers 404 to a read token kept to groups that asks for a source outside them, as if there
// were no such source; everyone else goes through to h.
func (s *Server) ofSource(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.maySource(r, r.PathValue("source")) {
			http.Error(w, "no such source", http.StatusNotFound)
			return
		}
		h(w, r)
	}
}

func (s *Server) secureCookies() bool { return strings.HasPrefix(s.Origin, "https://") }

func (s *Server) setCookie(w http.ResponseWriter, name, value string, maxAge time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: int(maxAge.Seconds()), Domain: s.CookieDomain,
		HttpOnly: true, Secure: s.secureCookies(), SameSite: http.SameSiteLaxMode,
	})
}

// errNotMember refuses a sign-in at an organization's address by someone who does not belong to it.
var errNotMember = errors.New("you are not a member of this organization; sign in at your own organization's address")

func (s *Server) startSession(w http.ResponseWriter, p *auth.Person) error {
	if s.HostMode {
		// The address picks the organization: sign in here only as one of its members.
		m, err := s.Auth.Member(p.ID)
		if err != nil {
			return err
		}
		if m.Role == "" {
			return errNotMember
		}
		p.Org, p.Role = m.Org, m.Role
	}
	token, err := s.Auth.NewSession(p)
	if err != nil {
		return err
	}
	s.setCookie(w, sessionCookie, token, auth.SessionTTL)
	return nil
}

func readJSON(r *http.Request, v any) error {
	return json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64<<10)).Decode(v)
}

func (s *Server) authRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/auth/email", s.limited(s.sameOrigin(s.emailSignIn)))
	mux.HandleFunc("POST /auth/link", s.limited(s.sameOrigin(s.useLink)))
	mux.HandleFunc("POST /api/v1/auth/passkey/login/begin", s.limited(s.sameOrigin(s.loginBegin)))
	mux.HandleFunc("POST /api/v1/auth/passkey/login/finish", s.limited(s.sameOrigin(s.loginFinish)))
	mux.HandleFunc("POST /api/v1/auth/passkey/register/begin", s.signedIn(false, s.registerBegin))
	mux.HandleFunc("POST /api/v1/auth/passkey/register/finish", s.signedIn(false, s.registerFinish))
	mux.HandleFunc("POST /api/v1/auth/signout", s.signedIn(false, s.signOut))
	mux.HandleFunc("GET /api/v1/me", s.signedIn(false, s.me))
	mux.HandleFunc("GET /api/v1/me/notifications", s.signedIn(false, s.myMail))
	mux.HandleFunc("PUT /api/v1/me/notifications", s.signedIn(false, s.myMail))

	mux.HandleFunc("GET /api/v1/admin/people", s.signedIn(true, s.listPeople))
	mux.HandleFunc("POST /api/v1/admin/invites", s.signedIn(true, s.invite))
	mux.HandleFunc("POST /api/v1/admin/enrollment-codes", s.signedIn(true, s.newEnrollmentCode))
	mux.HandleFunc("GET /api/v1/admin/group-keys", s.signedIn(true, s.listGroupKeys))
	mux.HandleFunc("POST /api/v1/admin/group-keys", s.signedIn(true, s.newGroupKey))
	mux.HandleFunc("POST /api/v1/admin/group-keys/{id}/revoke", s.signedIn(true, s.revokeGroupKey))
	mux.HandleFunc("GET /api/v1/admin/tokens", s.signedIn(true, s.listTokens))
	mux.HandleFunc("POST /api/v1/admin/tokens/{id}/revoke", s.signedIn(true, s.revokeToken))
	mux.HandleFunc("POST /api/v1/admin/minters", s.signedIn(true, s.newMinter))
	mux.HandleFunc("POST /api/v1/admin/deploy-tokens", s.signedIn(true, s.newDeployToken))
	mux.HandleFunc("POST /api/v1/admin/read-tokens", s.signedIn(true, s.newReadToken))
	mux.HandleFunc("GET /api/v1/admin/audit", s.signedIn(true, s.audit))

	mux.HandleFunc("POST /api/v1/enroll", s.machineLimited(s.enroll))
	mux.HandleFunc("POST /api/v1/mint", s.machineLimited(s.mint))
}

func (s *Server) emailSignIn(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email string `json:"email"`
	}
	if err := readJSON(r, &body); err != nil {
		http.Error(w, "want {\"email\": ...}", http.StatusBadRequest)
		return
	}
	if s.HostMode {
		// At an organization's address, a link goes only to its members; the answer is the same either way.
		p, err := s.Auth.PersonByEmail(body.Email)
		if err != nil {
			writeJSON(w, map[string]string{"status": "If that address has an account, a link is on its way."})
			return
		}
		if m, err := s.Auth.Member(p.ID); err != nil || m.Role == "" {
			writeJSON(w, map[string]string{"status": "If that address has an account, a link is on its way."})
			return
		}
	}
	if err := s.Auth.RequestSignIn(body.Email); err != nil {
		s.logger().Warn("sign-in link", "err", err)
	}
	writeJSON(w, map[string]string{"status": "If that address has an account, a link is on its way."})
}

// useLink takes the token from the form the dashboard's link page posts, rather than signing in on GET, so a
// mail scanner that fetches links does not use them up.
func (s *Server) useLink(w http.ResponseWriter, r *http.Request) {
	p, err := s.Auth.ConsumeLink(r.FormValue("token"))
	if err != nil {
		http.Error(w, "This link is used or expired. Ask for a new one.", http.StatusUnauthorized)
		return
	}
	if err := s.startSession(w, p); errors.Is(err, errNotMember) {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	} else if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) loginBegin(w http.ResponseWriter, r *http.Request) {
	assertion, data, err := s.WebAuthn.BeginDiscoverableLogin()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.setCookie(w, ceremonyCookie, s.ceremonies.put(data), ceremonyTTL)
	writeJSON(w, assertion)
}

func (s *Server) loginFinish(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(ceremonyCookie)
	data, ok := (*webauthn.SessionData)(nil), false
	if err == nil {
		data, ok = s.ceremonies.take(c.Value)
	}
	if !ok {
		http.Error(w, "start the sign-in again", http.StatusBadRequest)
		return
	}
	var found *auth.Person
	user, cred, err := s.WebAuthn.FinishPasskeyLogin(func(_, handle []byte) (webauthn.User, error) {
		p, err := s.Auth.PersonByHandle(handle)
		found = p
		return p, err
	}, *data, r)
	if err != nil || user == nil || found == nil {
		http.Error(w, "passkey not accepted", http.StatusUnauthorized)
		return
	}
	if err := s.Auth.SavePasskey(found, cred); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.Auth.Audit(found.Email, "sign in", "passkey")
	if err := s.startSession(w, found); errors.Is(err, errNotMember) {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	} else if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]string{"email": found.Email, "role": string(found.Role)})
}

func (s *Server) registerBegin(w http.ResponseWriter, r *http.Request) {
	p := person(r)
	var exclude []protocol.CredentialDescriptor
	for _, c := range p.WebAuthnCredentials() {
		exclude = append(exclude, c.Descriptor())
	}
	creation, data, err := s.WebAuthn.BeginRegistration(p,
		webauthn.WithResidentKeyRequirement(protocol.ResidentKeyRequirementRequired),
		webauthn.WithExclusions(exclude))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.setCookie(w, ceremonyCookie, s.ceremonies.put(data), ceremonyTTL)
	writeJSON(w, creation)
}

func (s *Server) registerFinish(w http.ResponseWriter, r *http.Request) {
	p := person(r)
	c, err := r.Cookie(ceremonyCookie)
	data, ok := (*webauthn.SessionData)(nil), false
	if err == nil {
		data, ok = s.ceremonies.take(c.Value)
	}
	if !ok {
		http.Error(w, "start adding the passkey again", http.StatusBadRequest)
		return
	}
	cred, err := s.WebAuthn.FinishRegistration(p, *data, r)
	if err != nil {
		http.Error(w, "passkey not accepted: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.Auth.SavePasskey(p, cred); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.Auth.Audit(p.Email, "passkey added", "")
	writeJSON(w, map[string]string{"status": "passkey added"})
}

func (s *Server) signOut(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.Auth.EndSession(c.Value)
	}
	s.setCookie(w, sessionCookie, "", -time.Second)
	// Signed out on purpose: no silent sign-in straight back in for the rest of the browser session.
	s.markTried(w)
	writeJSON(w, map[string]string{"status": "signed out"})
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	p := person(r)
	org, _ := s.Auth.OrgName(p.Org)
	out := map[string]any{"email": p.Email, "role": p.Role, "passkeys": len(p.WebAuthnCredentials()),
		"org": map[string]any{"id": p.Org, "name": org, "home": p.Org == 1, "url": s.Origin}, "multi_org": s.Orgs != nil, "hosts": s.HostMode}
	if s.SSO != nil {
		info := map[string]any{"name": s.SSO.Name(), "linked": false}
		if l, err := s.Auth.SSOLinkOf(p, s.SSO.Issuer()); err == nil {
			info["linked"], info["email"] = true, l.Email
		}
		out["sso"] = info
	}
	writeJSON(w, out)
}

func (s *Server) listPeople(w http.ResponseWriter, r *http.Request) {
	people, err := s.Auth.People()
	respond(w, map[string]any{"people": people}, err)
}

func (s *Server) invite(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email string    `json:"email"`
		Role  auth.Role `json:"role"`
	}
	if err := readJSON(r, &body); err != nil {
		http.Error(w, "want {\"email\": ..., \"role\": ...}", http.StatusBadRequest)
		return
	}
	if _, err := s.Auth.Invite(person(r).Email, body.Email, body.Role, true); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]string{"status": "invite sent to " + body.Email})
}

func (s *Server) newEnrollmentCode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Group string `json:"group"`
	}
	if err := readJSON(r, &body); err != nil {
		http.Error(w, "want {\"group\": ...}", http.StatusBadRequest)
		return
	}
	code, err := s.Auth.CreateEnrollmentCode(person(r).Email, body.Group)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"code": code, "expires_in_seconds": int(auth.EnrollmentCodeTTL.Seconds())})
}

func (s *Server) listGroupKeys(w http.ResponseWriter, r *http.Request) {
	keys, err := s.Auth.GroupKeys()
	respond(w, map[string]any{"group_keys": keys}, err)
}

func (s *Server) newGroupKey(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Group     string `json:"group"`
		ExpiresIn string `json:"expires_in"`
	}
	if err := readJSON(r, &body); err != nil {
		http.Error(w, "want {\"group\": ..., \"expires_in\": \"720h\"}", http.StatusBadRequest)
		return
	}
	ttl, err := time.ParseDuration(body.ExpiresIn)
	if err != nil || ttl <= 0 {
		http.Error(w, "expires_in must be a positive duration such as 720h", http.StatusBadRequest)
		return
	}
	key, k, err := s.Auth.CreateGroupKey(person(r).Email, body.Group, ttl)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"key": key, "group_key": k})
}

func (s *Server) revokeGroupKey(w http.ResponseWriter, r *http.Request) {
	err := s.Auth.RevokeGroupKey(person(r).Email, r.PathValue("id"))
	respond(w, map[string]string{"status": "revoked"}, err)
}

func (s *Server) listTokens(w http.ResponseWriter, r *http.Request) {
	tokens, err := s.Auth.Tokens()
	respond(w, map[string]any{"tokens": tokens}, err)
}

func (s *Server) revokeToken(w http.ResponseWriter, r *http.Request) {
	err := s.Auth.RevokeToken(person(r).Email, r.PathValue("id"))
	respond(w, map[string]string{"status": "revoked"}, err)
}

func (s *Server) newMinter(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &body); err != nil {
		http.Error(w, "want {\"name\": ...}", http.StatusBadRequest)
		return
	}
	token, id, err := s.Auth.CreateMinterToken(person(r).Email, body.Name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]string{"token": token, "id": id})
}

func (s *Server) newReadToken(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name    string   `json:"name"`
		Scopes  []string `json:"scopes"`
		Targets []string `json:"targets"`
		Groups  []string `json:"groups"`
	}
	if err := readJSON(r, &body); err != nil {
		http.Error(w, `want {"name": ..., "scopes": ["sources", "deployments"], "targets": [...], "groups": [...]}`, http.StatusBadRequest)
		return
	}
	token, id, err := s.Auth.CreateReadToken(person(r).Email, body.Name, body.Scopes, body.Targets, body.Groups)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]string{"token": token, "id": id, "name": body.Name})
}

func (s *Server) newDeployToken(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &body); err != nil {
		http.Error(w, "want {\"name\": ...}", http.StatusBadRequest)
		return
	}
	token, id, err := s.Auth.CreateDeployToken(person(r).Email, body.Name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]string{"token": token, "id": id})
}

func (s *Server) audit(w http.ResponseWriter, r *http.Request) {
	log, err := s.Auth.AuditLog(200)
	respond(w, map[string]any{"audit": log}, err)
}

// enroll trades an enrollment code or a group key for a source token. Machines call it, so it takes no
// cookie and needs no Origin.
func (s *Server) enroll(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Code     string `json:"code"`
		GroupKey string `json:"group_key"`
		Source   string `json:"source"`
	}
	if err := readJSON(r, &body); err != nil || (body.Code == "") == (body.GroupKey == "") {
		http.Error(w, "want {\"source\": ..., and one of \"code\" or \"group_key\"}", http.StatusBadRequest)
		return
	}
	credential := body.Code
	if body.GroupKey != "" {
		credential = body.GroupKey
	}
	token, err := s.Auth.Enroll(credential, body.Source)
	if errors.Is(err, auth.ErrInvalid) {
		http.Error(w, "code or key is used, expired or revoked", http.StatusUnauthorized)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), claimStatus(err))
		return
	}
	writeJSON(w, map[string]string{"token": token})
}

func (s *Server) mint(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Source string `json:"source"`
		TTL    string `json:"ttl"`
	}
	if err := readJSON(r, &body); err != nil {
		http.Error(w, "want {\"source\": ..., \"ttl\": \"12h\"}", http.StatusBadRequest)
		return
	}
	ttl, err := time.ParseDuration(body.TTL)
	if err != nil {
		http.Error(w, "ttl is required, such as \"12h\", at most 168h", http.StatusBadRequest)
		return
	}
	token, expires, err := s.Auth.Mint(bearer(r), body.Source, ttl)
	switch {
	case errors.Is(err, auth.ErrInvalid):
		http.Error(w, "token unknown or revoked", http.StatusUnauthorized)
	case errors.Is(err, auth.ErrForbidden):
		http.Error(w, "only a minter token may mint", http.StatusForbidden)
	case err != nil:
		http.Error(w, err.Error(), claimStatus(err))
	default:
		writeJSON(w, map[string]any{"token": token, "source": body.Source, "expires_ms": expires.UnixMilli()})
	}
}

// claimStatus answers 409 when a push token was refused because its source is in another group, and 400
// for any other refusal.
func claimStatus(err error) int {
	if errors.Is(err, auth.ErrSourceTaken) {
		return http.StatusConflict
	}
	return http.StatusBadRequest
}

func bearer(r *http.Request) string {
	v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return ""
	}
	return strings.TrimSpace(v)
}

func respond(w http.ResponseWriter, v any, err error) {
	switch {
	case errors.Is(err, auth.ErrNotFound):
		http.Error(w, "not found", http.StatusNotFound)
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	default:
		writeJSON(w, v)
	}
}
