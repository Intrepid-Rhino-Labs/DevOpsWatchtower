package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
)

// OrgControl is what the API asks of the collector about its organizations.
type OrgControl interface {
	// Started opens a new organization's database and starts its work.
	Started(id int64) error
	// Delete stops an organization's work and removes its database, its series and its record.
	Delete(ctx context.Context, id int64) error
	// Rules is an organization's alarm rules as YAML, and whether the dashboard may edit them (the home
	// organization's come from a file).
	Rules(id int64) (yaml string, editable bool, err error)
	// SetRules checks and saves an organization's rules and restarts its alarms and checks with them.
	SetRules(id int64, yaml, actor string) error
	// Renamed takes an organization's new name into its mail and status page.
	Renamed(id int64) error
	// URL is an organization's address; SetHandle gives it a new one.
	URL(id int64) string
	SetHandle(id int64, handle string) error
}

// Limits caps an organization other than the home one, so one cannot crowd out the rest.
type Limits struct {
	Sources int // sources pushing
	Series  int // series in memory
}

// Router sends each request to its organization's handler: by the tag in its token or enrollment code,
// else by its session's organization, else to the home organization's, which also serves sign-in and the
// dashboard's files.
type Router struct {
	Home http.Handler
	// Auth is the home organization's authentication, for reading sessions.
	Auth *auth.Service
	// Org is an organization's handler; nil when there is no such organization.
	Org func(id int64) http.Handler
	// Slug, when set, is the organization a public status page address belongs to; 0 when none.
	Slug func(slug string) int64
	// Domain, when set, puts each organization but the home one at <handle>.<Domain>, and HomeURL is the
	// collector's own (the home organization's); see hosts.
	Domain  string
	HomeURL string
}

func (rt *Router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if rt.Domain != "" {
		rt.hosts(w, r)
		return
	}
	if r.URL.Path == "/api/v1/host" {
		writeJSON(w, map[string]any{"hosts": false})
		return
	}
	if id := rt.orgOf(r); id > 1 {
		if h := rt.Org(id); h != nil {
			h.ServeHTTP(w, r)
			return
		}
	}
	rt.Home.ServeHTTP(w, r)
}

// StatusHost is the label of an address under domain (acme for acme.watch.example.com); "" for any other
// host, the domain itself included.
func StatusHost(host, domain string) string {
	if domain == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	label, ok := strings.CutSuffix(strings.ToLower(host), "."+strings.ToLower(domain))
	if !ok || label == "" || strings.Contains(label, ".") {
		return ""
	}
	return label
}

// AddressURL is an organization's address with its handle: the home URL's scheme and port, the handle as a
// subdomain of domain.
func AddressURL(homeURL, domain, handle string) string {
	scheme, port := "https", ""
	if u, err := url.Parse(homeURL); err == nil && u.Scheme != "" {
		scheme, port = u.Scheme, u.Port()
	}
	host := handle + "." + domain
	if port != "" {
		host += ":" + port
	}
	return scheme + "://" + host
}

// hosts routes by address: an organization's handle is its subdomain, where its people sign in and its
// status page is /status; the collector's own name is the home organization's, and where machines push,
// each by the organization its token names.
func (rt *Router) hosts(w http.ResponseWriter, r *http.Request) {
	if label := StatusHost(r.Host, rt.Domain); label != "" {
		id := int64(0)
		if rt.Slug != nil {
			id = rt.Slug(label)
		}
		rest := r.URL.Path
		if rest == "/confirm" || rest == "/unsubscribe" || rest == "/feed.atom" {
			rest = "/status" + rest // a link from before the page moved under /status
		}
		switch {
		case id == 0:
			http.Error(w, "No organization has this address.", http.StatusNotFound)
			return
		case id == 1:
			// The home organization has no address of its own: its old one leads to the collector's.
			if rest == "/" {
				rest = "/status"
			}
			http.Redirect(w, r, rt.HomeURL+rest+query(r), http.StatusMovedPermanently)
			return
		case rest != r.URL.Path:
			http.Redirect(w, r, rest+query(r), http.StatusMovedPermanently)
			return
		}
		h := rt.Org(id)
		if h == nil {
			http.Error(w, "No organization has this address.", http.StatusNotFound)
			return
		}
		if r.URL.Path == "/api/v1/host" {
			writeJSON(w, map[string]any{"handle": label, "home": false, "hosts": true})
			return
		}
		h.ServeHTTP(w, r)
		return
	}
	if r.URL.Path == "/api/v1/host" {
		writeJSON(w, map[string]any{"handle": "", "home": true, "hosts": true})
		return
	}
	// /status/<handle>/... of another organization, from before addresses: its own address now.
	if rest, ok := strings.CutPrefix(r.URL.Path, "/status/"); ok && rt.Slug != nil {
		slug, tail, _ := strings.Cut(rest, "/")
		if id := rt.Slug(slug); id > 1 {
			if tail != "" {
				tail = "/" + tail
			}
			http.Redirect(w, r, AddressURL(rt.HomeURL, rt.Domain, slug)+"/status"+tail+query(r), http.StatusMovedPermanently)
			return
		}
	}
	if id := rt.machineOrg(r); id > 1 {
		if h := rt.Org(id); h != nil {
			h.ServeHTTP(w, r)
			return
		}
	}
	rt.Home.ServeHTTP(w, r)
}

func query(r *http.Request) string {
	if r.URL.RawQuery == "" {
		return ""
	}
	return "?" + r.URL.RawQuery
}

// machineOrg is the organization a machine's credential names: a token's tag, or an enrollment code's in
// the body; 1 when there is none.
func (rt *Router) machineOrg(r *http.Request) int64 {
	if b := bearer(r); b != "" {
		return auth.OrgOf(b)
	}
	if r.Method == http.MethodPost && r.URL.Path == "/api/v1/enroll" {
		body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		r.Body = io.NopCloser(bytes.NewReader(body))
		if err != nil {
			return 1
		}
		var v struct {
			Code     string `json:"code"`
			GroupKey string `json:"group_key"`
		}
		json.Unmarshal(body, &v)
		if v.GroupKey != "" {
			return auth.OrgOf(v.GroupKey)
		}
		return auth.OrgOf(v.Code)
	}
	return 1
}

func (rt *Router) orgOf(r *http.Request) int64 {
	// A public status page is found by its address, whoever asks.
	if slug := StatusSlug(r.URL.Path); slug != "" && rt.Slug != nil {
		if id := rt.Slug(slug); id > 0 {
			return id
		}
	}
	if id := rt.machineOrg(r); id > 1 || bearer(r) != "" {
		return id
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		if id := rt.Auth.SessionOrg(c.Value); id > 0 {
			return id
		}
	}
	return 1
}

func (s *Server) orgRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/orgs", s.signedIn(false, s.listOrgs))
	mux.HandleFunc("POST /api/v1/orgs", s.signedIn(false, s.multi(s.createOrg)))
	mux.HandleFunc("POST /api/v1/orgs/switch", s.signedIn(false, s.switchOrg))
	mux.HandleFunc("POST /api/v1/signup", s.limited(s.sameOrigin(s.signUp)))
	mux.HandleFunc("GET /api/v1/signup", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]bool{"enabled": s.SignUp && s.Orgs != nil})
	})
	mux.HandleFunc("PUT /api/v1/admin/org", s.signedIn(true, s.renameOrg))
	mux.HandleFunc("DELETE /api/v1/admin/org", s.signedIn(true, s.multi(s.deleteOrg)))
	mux.HandleFunc("PUT /api/v1/admin/people/{email}", s.signedIn(true, s.setRole))
	mux.HandleFunc("DELETE /api/v1/admin/people/{email}", s.signedIn(true, s.removeMember))
	mux.HandleFunc("GET /api/v1/admin/rules", s.signedIn(true, s.multi(s.getRules)))
	mux.HandleFunc("PUT /api/v1/admin/rules", s.signedIn(true, s.multi(s.putRules)))
}

// multi answers 404 on a collector without organizations.
func (s *Server) multi(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.Orgs == nil {
			http.NotFound(w, r)
			return
		}
		h(w, r)
	}
}

func (s *Server) listOrgs(w http.ResponseWriter, r *http.Request) {
	p := person(r)
	orgs, err := s.Auth.OrgsOf(p.ID)
	out := make([]map[string]any, 0, len(orgs))
	for _, o := range orgs {
		m := map[string]any{"id": o.ID, "name": o.Name, "role": o.Role, "created": o.Created}
		if s.Orgs != nil && s.HostMode {
			m["url"] = s.Orgs.URL(o.ID)
		}
		out = append(out, m)
	}
	respond(w, map[string]any{"current": p.Org, "orgs": out, "multi_org": s.Orgs != nil, "signup": s.SignUp, "hosts": s.HostMode}, err)
}

func (s *Server) createOrg(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &body); err != nil {
		http.Error(w, `want {"name": ...}`, http.StatusBadRequest)
		return
	}
	p := person(r)
	id, err := s.Auth.CreateOrg(p, body.Name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.Orgs.Started(id); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	c, _ := r.Cookie(sessionCookie)
	if err := s.Auth.SwitchOrg(c.Value, p, id); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.Auth.Audit(p.Email, "create organization", body.Name)
	out := map[string]any{"id": id}
	if s.HostMode {
		out["url"] = s.Orgs.URL(id)
	}
	writeJSON(w, out)
}

func (s *Server) switchOrg(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID int64 `json:"id"`
	}
	if err := readJSON(r, &body); err != nil {
		http.Error(w, `want {"id": ...}`, http.StatusBadRequest)
		return
	}
	c, _ := r.Cookie(sessionCookie)
	if err := s.Auth.SwitchOrg(c.Value, person(r), body.ID); errors.Is(err, auth.ErrNotFound) {
		http.Error(w, "not one of your organizations", http.StatusNotFound)
		return
	} else if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"id": body.ID})
}

// signUp mails a link that creates an organization. It answers the same whether or not the address has an
// account, and 404 when the collector does not allow sign-up.
func (s *Server) signUp(w http.ResponseWriter, r *http.Request) {
	if !s.SignUp || s.Orgs == nil {
		http.NotFound(w, r)
		return
	}
	var body struct {
		Email string `json:"email"`
		Name  string `json:"name"`
	}
	if err := readJSON(r, &body); err != nil {
		http.Error(w, `want {"email": ..., "name": ...}`, http.StatusBadRequest)
		return
	}
	if err := s.Auth.SignUp(body.Email, body.Name); err != nil {
		if errors.Is(err, auth.ErrOrgName) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.logger().Warn("sign-up", "err", err)
	}
	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, map[string]string{"status": "if the address can receive mail, a link is on its way"})
}

func (s *Server) renameOrg(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name   string `json:"name"`
		Handle string `json:"handle"`
	}
	if err := readJSON(r, &body); err != nil {
		http.Error(w, `want {"name": ..., "handle": ...}`, http.StatusBadRequest)
		return
	}
	if err := s.Auth.RenameOrg(person(r).Email, body.Name); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if body.Handle != "" && s.HostMode && s.Orgs != nil && s.Auth.OrgID() != 1 {
		// A new address: the organization moves there, and the dashboard follows.
		if err := s.Orgs.SetHandle(s.Auth.OrgID(), body.Handle); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.Auth.Audit(person(r).Email, "organization address", body.Handle)
		writeJSON(w, map[string]string{"name": body.Name, "url": s.Orgs.URL(s.Auth.OrgID())})
		return
	}
	if s.Orgs != nil {
		if err := s.Orgs.Renamed(s.Auth.OrgID()); err != nil {
			s.logger().Error("organization renamed", "err", err)
		}
	}
	writeJSON(w, map[string]string{"name": body.Name})
}

// deleteOrg removes the organization and everything in it. The body must repeat its name. The session
// moves to another of the person's organizations, if they have one.
func (s *Server) deleteOrg(w http.ResponseWriter, r *http.Request) {
	p := person(r)
	if p.Org == 1 {
		http.Error(w, "the home organization cannot be deleted", http.StatusBadRequest)
		return
	}
	var body struct {
		Confirm string `json:"confirm"`
	}
	name, _ := s.Auth.OrgName(p.Org)
	if err := readJSON(r, &body); err != nil || body.Confirm != name {
		http.Error(w, "confirm with the organization's name", http.StatusBadRequest)
		return
	}
	next := int64(0)
	if orgs, err := s.Auth.OrgsOf(p.ID); err == nil {
		for _, o := range orgs {
			if o.ID != p.Org {
				next = o.ID
				break
			}
		}
	}
	c, _ := r.Cookie(sessionCookie)
	if next != 0 {
		s.Auth.SwitchOrg(c.Value, p, next)
	}
	if err := s.Orgs.Delete(r.Context(), p.Org); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.logger().Info("organization deleted", "org", p.Org, "name", name, "by", p.Email)
	out := map[string]any{"deleted": p.Org, "now": next}
	if s.HostMode {
		out["url"] = s.Orgs.URL(max(next, 1))
	}
	writeJSON(w, out)
}

func (s *Server) setRole(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Role auth.Role `json:"role"`
	}
	if err := readJSON(r, &body); err != nil {
		http.Error(w, `want {"role": ...}`, http.StatusBadRequest)
		return
	}
	memberChange(w, s.Auth.SetRole(person(r).Email, r.PathValue("email"), body.Role))
}

func (s *Server) removeMember(w http.ResponseWriter, r *http.Request) {
	memberChange(w, s.Auth.RemoveMember(person(r).Email, r.PathValue("email")))
}

func memberChange(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, auth.ErrNotFound):
		http.Error(w, "no such member", http.StatusNotFound)
	case errors.Is(err, auth.ErrLastAdmin), errors.Is(err, auth.ErrRole):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case err != nil:
		http.Error(w, err.Error(), http.StatusBadRequest)
	default:
		writeJSON(w, map[string]string{"status": "saved"})
	}
}

func (s *Server) getRules(w http.ResponseWriter, r *http.Request) {
	yaml, editable, err := s.Orgs.Rules(s.Auth.OrgID())
	respond(w, map[string]any{"yaml": yaml, "editable": editable}, err)
}

func (s *Server) putRules(w http.ResponseWriter, r *http.Request) {
	var body struct {
		YAML string `json:"yaml"`
	}
	if err := readJSON(r, &body); err != nil {
		http.Error(w, `want {"yaml": ...}`, http.StatusBadRequest)
		return
	}
	if err := s.Orgs.SetRules(s.Auth.OrgID(), body.YAML, person(r).Email); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]string{"status": "saved"})
}

// overLimit says why a push from source must wait, or "" when it may go: a new source past the
// organization's limit of sources, or any source while its series in memory are past theirs. The series
// count is read at most every 30 seconds.
func (s *Server) overLimit(source string) string {
	if s.Limits == nil {
		return ""
	}
	if s.Limits.Sources > 0 {
		srcs := s.Store.Sources()
		known := false
		for _, x := range srcs {
			if x.Name == source {
				known = true
				break
			}
		}
		if !known && len(srcs) >= s.Limits.Sources {
			return fmt.Sprintf("this organization already has its limit of %d sources", s.Limits.Sources)
		}
	}
	if s.Limits.Series > 0 {
		s.seriesMu.Lock()
		if now := s.now(); now.Sub(s.seriesAt) > 30*time.Second {
			s.seriesN, s.seriesAt = s.Store.SeriesCount(), now
		}
		n := s.seriesN
		s.seriesMu.Unlock()
		if n >= s.Limits.Series {
			return fmt.Sprintf("this organization has its limit of %d series in memory; older ones leave after a few hours without samples", s.Limits.Series)
		}
	}
	return ""
}
