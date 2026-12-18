package api

import (
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/status"
)

// StatusSlug is the address in a public status page path (/status/<slug>... or /api/v1/status/<slug>...),
// or "" for any other path.
func StatusSlug(path string) string {
	for _, p := range []string{"/api/v1/status/", "/status/"} {
		if rest, ok := strings.CutPrefix(path, p); ok {
			slug, _, _ := strings.Cut(rest, "/")
			return slug
		}
	}
	return ""
}

func (s *Server) statusRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/status/{slug}", s.publicStatus)
	mux.HandleFunc("POST /api/v1/status/{slug}/subscribe", s.limited(s.sameOrigin(s.subscribe)))
	mux.HandleFunc("POST /api/v1/status/{slug}/confirm", s.limited(s.sameOrigin(s.confirmSubscription)))
	mux.HandleFunc("POST /api/v1/status/{slug}/unsubscribe", s.limited(s.unsubscribe))
	mux.HandleFunc("GET /status/{slug}/feed.atom", s.statusFeed)
	// This address's own page, without naming it: /status on an organization's address.
	mux.HandleFunc("GET /api/v1/page", s.publicStatus)
	mux.HandleFunc("POST /api/v1/page/subscribe", s.limited(s.sameOrigin(s.subscribe)))
	mux.HandleFunc("POST /api/v1/page/confirm", s.limited(s.sameOrigin(s.confirmSubscription)))
	mux.HandleFunc("POST /api/v1/page/unsubscribe", s.limited(s.unsubscribe))
	mux.HandleFunc("GET /status/feed.atom", s.statusFeed)

	mux.HandleFunc("GET /api/v1/admin/status", s.signedIn(false, s.statusAdmin))
	mux.HandleFunc("GET /api/v1/admin/status/preview", s.signedIn(false, s.statusPreview))
	mux.HandleFunc("PUT /api/v1/admin/status/page", s.signedIn(true, s.setStatusPage))
	mux.HandleFunc("PUT /api/v1/admin/status/auto", s.signedIn(true, s.setStatusAuto))
	mux.HandleFunc("POST /api/v1/admin/status/show", s.signedIn(true, s.showOnStatus))
	mux.HandleFunc("POST /api/v1/admin/status/components/sort", s.signedIn(true, func(w http.ResponseWriter, r *http.Request) {
		if err := s.Status.SortComponents(); err != nil {
			statusErr(w, err)
			return
		}
		writeJSON(w, map[string]string{"status": "sorted"})
	}))
	mux.HandleFunc("GET /api/v1/names", s.signedIn(false, func(w http.ResponseWriter, r *http.Request) {
		// names are the ones admins gave. reported are the ones servers report for themselves, only labels
		// to show beside the source, and hidden the sources whose reported name another already goes by.
		names, err := s.Status.Names()
		out := map[string]any{"names": names}
		if err == nil && s.Names != nil {
			out["reported"], out["hidden"], err = s.Names.Names()
		}
		respond(w, out, err)
	}))
	mux.HandleFunc("PUT /api/v1/admin/names", s.signedIn(true, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Key  string `json:"key"`
			Name string `json:"name"`
		}
		if err := readJSON(r, &body); err != nil {
			http.Error(w, `want {"key": ..., "name": ...}`, http.StatusBadRequest)
			return
		}
		if err := s.Status.SetName(person(r).Email, body.Key, body.Name); err != nil {
			statusErr(w, err)
			return
		}
		writeJSON(w, map[string]string{"status": "saved"})
	}))
	mux.HandleFunc("POST /api/v1/admin/status/components", s.signedIn(true, s.addComponent))
	mux.HandleFunc("PUT /api/v1/admin/status/components/{id}", s.signedIn(true, s.updateComponent))
	mux.HandleFunc("DELETE /api/v1/admin/status/components/{id}", s.signedIn(true, s.deleteComponent))
	mux.HandleFunc("POST /api/v1/admin/status/incidents", s.signedIn(true, s.createIncident))
	mux.HandleFunc("POST /api/v1/admin/status/incidents/{id}/updates", s.signedIn(true, s.postIncidentUpdate))
	mux.HandleFunc("DELETE /api/v1/admin/status/incidents/{id}", s.signedIn(true, s.deleteIncident))
	mux.HandleFunc("GET /api/v1/admin/status/subscribers", s.signedIn(true, s.listSubscribers))
	mux.HandleFunc("DELETE /api/v1/admin/status/subscribers/{id}", s.signedIn(true, s.removeSubscriber))
}

// statusErr answers a status error: 400 for bad input, 404 for something missing or a page not published.
func statusErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, status.ErrInvalid), errors.Is(err, status.ErrSlugTaken):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, status.ErrNotFound), errors.Is(err, status.ErrDisabled):
		http.Error(w, err.Error(), http.StatusNotFound)
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// ownPage checks the slug in the path is this organization's published page.
func (s *Server) ownPage(w http.ResponseWriter, r *http.Request) bool {
	if s.Status == nil {
		http.NotFound(w, r)
		return false
	}
	page, err := s.Status.Page()
	slug := strings.ToLower(r.PathValue("slug"))
	if err != nil || !page.Enabled || (slug != "" && (page.Slug == "" || page.Slug != slug)) {
		http.Error(w, "no such status page", http.StatusNotFound)
		return false
	}
	return true
}

func (s *Server) publicStatus(w http.ResponseWriter, r *http.Request) {
	if !s.ownPage(w, r) {
		return
	}
	v, err := s.Status.Public(r.Context())
	if err != nil {
		statusErr(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	writeJSON(w, v)
}

func (s *Server) subscribe(w http.ResponseWriter, r *http.Request) {
	if !s.ownPage(w, r) {
		return
	}
	var body struct {
		Email       string `json:"email"`
		Incidents   bool   `json:"incidents"`
		Maintenance bool   `json:"maintenance"`
		Deployments bool   `json:"deployments"`
	}
	if err := readJSON(r, &body); err != nil {
		http.Error(w, `want {"email": ..., "incidents": ..., "maintenance": ..., "deployments": ...}`, http.StatusBadRequest)
		return
	}
	if err := s.Status.Subscribe(body.Email, body.Incidents, body.Maintenance, body.Deployments); err != nil {
		if errors.Is(err, status.ErrInvalid) {
			statusErr(w, err)
			return
		}
		s.logger().Warn("status subscribe", "err", err)
	}
	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, map[string]string{"status": "check your email for a link to confirm"})
}

func (s *Server) confirmSubscription(w http.ResponseWriter, r *http.Request) {
	if !s.ownPage(w, r) {
		return
	}
	var body struct {
		Token string `json:"token"`
	}
	readJSON(r, &body)
	email, err := s.Status.Confirm(body.Token)
	if err != nil {
		http.Error(w, "This link is used up or expired. Subscribe again.", http.StatusNotFound)
		return
	}
	writeJSON(w, map[string]string{"email": email})
}

// unsubscribe takes the token as JSON from the page, or as a form or query value from a mail client's
// one-click unsubscribe, which sends no Origin.
func (s *Server) unsubscribe(w http.ResponseWriter, r *http.Request) {
	if !s.ownPage(w, r) {
		return
	}
	token := r.URL.Query().Get("token")
	if token == "" {
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			var body struct {
				Token string `json:"token"`
			}
			readJSON(r, &body)
			token = body.Token
		} else {
			token = r.FormValue("token")
		}
	}
	email, err := s.Status.Unsubscribe(token)
	if err != nil {
		http.Error(w, "No subscription for this link; it may be gone already.", http.StatusNotFound)
		return
	}
	writeJSON(w, map[string]string{"email": email})
}

type atomFeed struct {
	XMLName xml.Name    `xml:"http://www.w3.org/2005/Atom feed"`
	Title   string      `xml:"title"`
	ID      string      `xml:"id"`
	Updated string      `xml:"updated"`
	Link    []atomLink  `xml:"link"`
	Entries []atomEntry `xml:"entry"`
}

type atomLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr,omitempty"`
}

type atomEntry struct {
	Title   string   `xml:"title"`
	ID      string   `xml:"id"`
	Updated string   `xml:"updated"`
	Link    atomLink `xml:"link"`
	Content struct {
		Type string `xml:"type,attr"`
		Body string `xml:",chardata"`
	} `xml:"content"`
}

// statusFeed is the page's incidents and maintenance as an Atom feed, one entry per update.
func (s *Server) statusFeed(w http.ResponseWriter, r *http.Request) {
	if !s.ownPage(w, r) {
		return
	}
	v, err := s.Status.Public(r.Context())
	if err != nil {
		statusErr(w, err)
		return
	}
	page := s.Status.PageURL()
	stamp := func(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339) }
	f := atomFeed{Title: v.Title + " status", ID: page, Updated: stamp(v.Updated), Link: []atomLink{{Href: page}, {Href: page + "/feed.atom", Rel: "self"}}}
	for _, group := range [][]status.Incident{v.Active, v.Upcoming, v.Recent} {
		for _, in := range group {
			for _, u := range in.Updates {
				e := atomEntry{Title: fmt.Sprintf("%s: %s", strings.ReplaceAll(u.Status, "_", " "), in.Title), ID: fmt.Sprintf("%s/incidents/%d/%d", page, in.ID, u.At),
					Updated: stamp(u.At), Link: atomLink{Href: page}}
				e.Content.Type, e.Content.Body = "text", u.Body
				f.Entries = append(f.Entries, e)
			}
		}
	}
	w.Header().Set("Content-Type", "application/atom+xml; charset=utf-8")
	w.Write([]byte(xml.Header))
	xml.NewEncoder(w).Encode(f)
}

func (s *Server) statusAdmin(w http.ResponseWriter, r *http.Request) {
	if s.Status == nil {
		http.NotFound(w, r)
		return
	}
	candidates, err := s.Status.Candidates()
	if err != nil {
		statusErr(w, err)
		return
	}
	page, err := s.Status.Page()
	if err != nil {
		statusErr(w, err)
		return
	}
	comps, err := s.Status.Components()
	if err != nil {
		statusErr(w, err)
		return
	}
	incidents, err := s.Status.Incidents(s.now().AddDate(0, 0, -status.History).UnixMilli())
	if err != nil {
		statusErr(w, err)
		return
	}
	subs, _ := s.Status.Subscribers()
	confirmed := 0
	for _, x := range subs {
		if x.Confirmed {
			confirmed++
		}
	}
	// What a component may follow: the organization's checks, sources and groups.
	var probes []string
	if s.Alarms != nil && s.Alarms.Rules != nil {
		for _, p := range s.Alarms.Rules.Probes.HTTP {
			probes = append(probes, p.Name)
		}
	}
	var sources []string
	for _, src := range s.Store.Sources() {
		sources = append(sources, src.Name)
	}
	groups := map[string]bool{}
	if g, err := s.Auth.SourceGroups(); err == nil {
		for _, name := range g {
			if name != "" {
				groups[name] = true
			}
		}
	}
	groupList := []string{}
	for g := range groups {
		groupList = append(groupList, g)
	}
	writeJSON(w, map[string]any{"page": page, "components": comps, "candidates": candidates, "recommended": status.Recommended, "incidents": incidents, "subscribers": confirmed, "waiting": len(subs) - confirmed,
		"url": s.Status.PageURL(), "options": map[string]any{"probes": nonNil(probes), "sources": nonNil(sources), "groups": groupList}})
}

func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func (s *Server) statusPreview(w http.ResponseWriter, r *http.Request) {
	if s.Status == nil {
		http.NotFound(w, r)
		return
	}
	v, err := s.Status.Preview(r.Context())
	if err != nil {
		statusErr(w, err)
		return
	}
	writeJSON(w, v)
}

func (s *Server) setStatusPage(w http.ResponseWriter, r *http.Request) {
	var p status.Page
	if err := readJSON(r, &p); err != nil {
		http.Error(w, "want the page's settings", http.StatusBadRequest)
		return
	}
	if err := s.Status.SetPage(p); err != nil {
		statusErr(w, err)
		return
	}
	s.Auth.Audit(person(r).Email, "status page", fmt.Sprintf("%s, published %t", p.Slug, p.Enabled))
	page, _ := s.Status.Page()
	writeJSON(w, page)
}

func pathID(r *http.Request) int64 {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id
}

func (s *Server) addComponent(w http.ResponseWriter, r *http.Request) {
	var c status.Component
	if err := readJSON(r, &c); err != nil {
		http.Error(w, "want a component", http.StatusBadRequest)
		return
	}
	c, err := s.Status.AddComponent(c)
	if err != nil {
		statusErr(w, err)
		return
	}
	writeJSON(w, c)
}

func (s *Server) updateComponent(w http.ResponseWriter, r *http.Request) {
	var c status.Component
	if err := readJSON(r, &c); err != nil {
		http.Error(w, "want a component", http.StatusBadRequest)
		return
	}
	c.ID = pathID(r)
	if err := s.Status.UpdateComponent(c); err != nil {
		statusErr(w, err)
		return
	}
	writeJSON(w, c)
}

func (s *Server) deleteComponent(w http.ResponseWriter, r *http.Request) {
	if err := s.Status.DeleteComponent(pathID(r)); err != nil {
		statusErr(w, err)
		return
	}
	writeJSON(w, map[string]string{"status": "deleted"})
}

func (s *Server) createIncident(w http.ResponseWriter, r *http.Request) {
	var n status.NewIncident
	if err := readJSON(r, &n); err != nil {
		http.Error(w, "want an incident", http.StatusBadRequest)
		return
	}
	in, err := s.Status.Create(person(r).Email, n)
	if err != nil {
		statusErr(w, err)
		return
	}
	s.Auth.Audit(person(r).Email, "status "+in.Kind, in.Title)
	writeJSON(w, in)
}

func (s *Server) postIncidentUpdate(w http.ResponseWriter, r *http.Request) {
	var u status.PostUpdate
	if err := readJSON(r, &u); err != nil {
		http.Error(w, "want an update", http.StatusBadRequest)
		return
	}
	in, err := s.Status.Post(person(r).Email, pathID(r), u)
	if err != nil {
		statusErr(w, err)
		return
	}
	writeJSON(w, in)
}

func (s *Server) deleteIncident(w http.ResponseWriter, r *http.Request) {
	if err := s.Status.DeleteIncident(pathID(r)); err != nil {
		statusErr(w, err)
		return
	}
	s.Auth.Audit(person(r).Email, "delete status incident", r.PathValue("id"))
	writeJSON(w, map[string]string{"status": "deleted"})
}

func (s *Server) listSubscribers(w http.ResponseWriter, r *http.Request) {
	subs, err := s.Status.Subscribers()
	respond(w, map[string]any{"subscribers": subs}, err)
}

func (s *Server) removeSubscriber(w http.ResponseWriter, r *http.Request) {
	if err := s.Status.RemoveSubscriber(pathID(r)); err != nil {
		statusErr(w, err)
		return
	}
	writeJSON(w, map[string]string{"status": "removed"})
}

func (s *Server) setStatusAuto(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Auto      bool     `json:"auto"`
		AutoKinds []string `json:"auto_kinds"`
		Exclude   []string `json:"exclude"`
	}
	if err := readJSON(r, &body); err != nil {
		http.Error(w, `want {"auto": ..., "auto_kinds": [...], "exclude": [...]}`, http.StatusBadRequest)
		return
	}
	if err := s.Status.SetAuto(body.Auto, body.AutoKinds, body.Exclude); err != nil {
		statusErr(w, err)
		return
	}
	s.Auth.Audit(person(r).Email, "status page listing", fmt.Sprintf("automatic %t: %s; excluding %s", body.Auto, strings.Join(body.AutoKinds, ", "), strings.Join(body.Exclude, ", ")))
	writeJSON(w, map[string]string{"status": "saved"})
}

func (s *Server) showOnStatus(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind  string `json:"kind"`
		Ref   string `json:"ref"`
		Name  string `json:"name"`
		Shown bool   `json:"shown"`
	}
	if err := readJSON(r, &body); err != nil {
		http.Error(w, `want {"kind": ..., "ref": ..., "shown": ...}`, http.StatusBadRequest)
		return
	}
	if err := s.Status.Show(body.Kind, body.Ref, body.Name, body.Shown); err != nil {
		statusErr(w, err)
		return
	}
	writeJSON(w, map[string]string{"status": "saved"})
}
