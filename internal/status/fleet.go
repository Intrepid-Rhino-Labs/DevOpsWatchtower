package status

import (
	"database/sql"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"
)

// Kinds of thing in a fleet a page can list.
const (
	KindCheck   = "probe"   // an uptime check
	KindService = "service" // an ECS service the collector imports
	KindSource  = "source"  // a host or an app that pushes
	KindGroup   = "group"   // a group of sources
)

// Recommended is what a page lists by itself unless told otherwise: what customers reach, the uptime
// checks and the services, not the machines behind them.
var Recommended = []string{KindCheck, KindService}

// Candidate is one thing in the fleet the page could list, and whether it does.
type Candidate struct {
	Kind string `json:"kind"`
	Ref  string `json:"ref"`
	// Name is what the page calls it: its component's name when shown, else the thing's own name.
	Name      string `json:"name"`
	Shown     bool   `json:"shown"`
	Component int64  `json:"component,omitempty"`
	// Auto says the page lists it by itself; Excluded, that an exclude pattern keeps it off.
	Auto     bool `json:"auto,omitempty"`
	Excluded bool `json:"excluded,omitempty"`
}

func lines(s, sep string) []string {
	out := []string{}
	for _, l := range strings.Split(s, sep) {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// ownName is a thing's name as people know it: an ECS service's without its source prefix.
func ownName(ref string) string { return strings.TrimPrefix(ref, "ecs-service:") }

// componentKind is the kind of component that follows a thing: a service is a source to follow.
func componentKind(kind string) string {
	if kind == KindService {
		return "source"
	}
	return kind
}

// excluded says whether a pattern (path.Match: * and ?, case-insensitive) matches a thing's name.
func excluded(patterns []string, name string) bool {
	for _, p := range patterns {
		if ok, _ := path.Match(strings.ToLower(p), strings.ToLower(name)); ok {
			return true
		}
	}
	return false
}

// excludes says whether a pattern matches a thing by its display name or its own.
func excludes(patterns []string, c Candidate) bool {
	return excluded(patterns, c.Name) || excluded(patterns, ownName(c.Ref))
}

// fleet lists what the organization has, by kind: its uptime checks, its imported ECS services, its other
// sources, and its groups.
func (s *Service) fleet() []Candidate {
	var out []Candidate
	if s.Probes != nil {
		for _, p := range s.Probes() {
			out = append(out, Candidate{Kind: KindCheck, Ref: p})
		}
	}
	for _, src := range s.Store.Sources() {
		switch {
		case strings.HasPrefix(src.Name, "ecs-service:"):
			if src.Stream == "ecs-import" {
				out = append(out, Candidate{Kind: KindService, Ref: src.Name})
			}
		case src.Name == "watchtower", strings.HasPrefix(src.Name, "ecs:"), src.Stream == "ecs-import", src.Stream == "ecs-tasks":
		case s.Skip != nil && s.Skip(src.Name):
		default:
			out = append(out, Candidate{Kind: KindSource, Ref: src.Name})
		}
	}
	groups, _ := s.groups()
	seen := map[string]bool{}
	for _, g := range groups {
		if g != "" && !seen[g] {
			seen[g] = true
			out = append(out, Candidate{Kind: KindGroup, Ref: g})
		}
	}
	names, _ := s.Names()
	for i := range out {
		out[i].Name = ownName(out[i].Ref)
		if n := names[NameKey(out[i].Kind, out[i].Ref)]; n != "" {
			out[i].Name = n
		}
	}
	slices.SortFunc(out, func(a, b Candidate) int {
		if c := strings.Compare(a.Kind, b.Kind); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

// Candidates lists the fleet with what the page shows of it, after bringing the page's automatic
// components up to date.
func (s *Service) Candidates() ([]Candidate, error) {
	if err := s.Sync(); err != nil {
		return nil, err
	}
	page, err := s.Page()
	if err != nil {
		return nil, err
	}
	comps, err := s.Components()
	if err != nil {
		return nil, err
	}
	out := s.fleet()
	for i, c := range out {
		out[i].Excluded = page.Auto && slices.Contains(page.AutoKinds, c.Kind) && excludes(page.Exclude, c)
		for _, comp := range comps {
			if comp.Kind == componentKind(c.Kind) && comp.Ref == c.Ref {
				out[i].Shown, out[i].Component, out[i].Name, out[i].Auto = true, comp.ID, comp.Name, comp.Auto
			}
		}
	}
	if out == nil {
		out = []Candidate{}
	}
	return out, nil
}

// SetAuto turns the automatic listing on or off, with its kinds and exclude patterns, and syncs.
func (s *Service) SetAuto(auto bool, kinds, exclude []string) error {
	for _, k := range kinds {
		if !slices.Contains([]string{KindCheck, KindService, KindSource, KindGroup}, k) {
			return fmt.Errorf("%w: kinds are probe, service, source and group", ErrInvalid)
		}
	}
	var clean []string
	for _, p := range exclude {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		if _, err := path.Match(p, ""); err != nil || len(p) > 100 {
			return fmt.Errorf("%w: %q is not a pattern (use * and ?)", ErrInvalid, p)
		}
		clean = append(clean, p)
	}
	if len(clean) > 100 {
		return fmt.Errorf("%w: at most 100 exclude patterns", ErrInvalid)
	}
	if _, err := s.DB.Exec(`INSERT INTO status_page (id, title, auto, auto_kinds, exclude, updated) VALUES (1, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET auto = excluded.auto, auto_kinds = excluded.auto_kinds, exclude = excluded.exclude, updated = excluded.updated`,
		s.OrgName, auto, strings.Join(kinds, ","), strings.Join(clean, "\n"), s.now().Unix()); err != nil {
		return err
	}
	return s.Sync()
}

// Show puts a thing from the fleet on the page, by its own name or the one given, or takes it off. Taking
// off something the page lists by itself adds its name to the exclude patterns, so it stays off.
func (s *Service) Show(kind, ref, name string, shown bool) error {
	var found *Candidate
	for _, c := range s.fleet() {
		if c.Kind == kind && c.Ref == ref {
			found = &c
			break
		}
	}
	if found == nil {
		return ErrNotFound
	}
	if name = strings.TrimSpace(name); name == "" {
		name = found.Name
	}
	var id int64
	var auto bool
	err := s.DB.QueryRow(`SELECT id, auto FROM status_components WHERE kind = ? AND ref = ?`, componentKind(kind), ref).Scan(&id, &auto)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if !shown {
			return nil
		}
		page, _ := s.Page()
		if page.Auto && excludes(page.Exclude, *found) {
			// Shown by hand, a thing an exclude pattern matched comes off the list of exclusions.
			var keep []string
			for _, p := range page.Exclude {
				if !excludes([]string{p}, *found) {
					keep = append(keep, p)
				}
			}
			s.DB.Exec(`UPDATE status_page SET exclude = ? WHERE id = 1`, strings.Join(keep, "\n"))
		}
		_, err := s.AddComponent(Component{Name: name, Kind: componentKind(kind), Ref: ref})
		return err
	case err != nil:
		return err
	case shown:
		if name != found.Name {
			// A new name for something in the fleet is its name everywhere.
			return s.SetName("status page", NameKey(kind, ref), name)
		}
		return nil
	}
	if auto {
		page, _ := s.Page()
		if !excludes(page.Exclude, *found) {
			page.Exclude = append(page.Exclude, found.Name)
			if _, err := s.DB.Exec(`UPDATE status_page SET exclude = ? WHERE id = 1`, strings.Join(page.Exclude, "\n")); err != nil {
				return err
			}
		}
	}
	return s.DeleteComponent(id)
}

// Sync brings the page's automatic components in line with the fleet: one for each thing of the chosen
// kinds that no pattern excludes, none for what has gone or is now excluded. Components added by hand stay.
// It runs at most once a minute unless the settings change.
func (s *Service) Sync() error {
	page, err := s.Page()
	if err != nil {
		return err
	}
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	want := map[string]Candidate{}
	if page.Auto {
		for _, c := range s.fleet() {
			if slices.Contains(page.AutoKinds, c.Kind) && !excludes(page.Exclude, c) {
				want[componentKind(c.Kind)+"|"+c.Ref] = c
			}
		}
	}
	comps, err := s.Components()
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for _, c := range comps {
		key := c.Kind + "|" + c.Ref
		have[key] = true
		w, ok := want[key]
		if c.Auto && !ok {
			if err := s.DeleteComponent(c.ID); err != nil {
				return err
			}
		} else if c.Auto && w.Name != c.Name {
			s.DB.Exec(`UPDATE status_components SET name = ? WHERE id = ?`, w.Name, c.ID)
		}
	}
	for key, c := range want {
		if have[key] {
			continue
		}
		added, err := s.AddComponent(Component{Name: c.Name, Kind: componentKind(c.Kind), Ref: c.Ref})
		if err != nil {
			if errors.Is(err, ErrInvalid) {
				break // the page is full
			}
			return err
		}
		if _, err := s.DB.Exec(`UPDATE status_components SET auto = 1 WHERE id = ?`, added.ID); err != nil {
			return err
		}
	}
	s.synced = s.now()
	return nil
}

// maybeSync syncs if the last sync was more than a minute ago, for the public page.
func (s *Service) maybeSync() {
	s.syncMu.Lock()
	stale := s.now().Sub(s.synced) > time.Minute
	s.syncMu.Unlock()
	if stale {
		if err := s.Sync(); err != nil {
			s.logger().Warn("status page sync", "err", err)
		}
	}
}

func slicesSortByName(comps []Component) {
	slices.SortStableFunc(comps, func(a, b Component) int { return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)) })
}
