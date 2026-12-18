package auth

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// What a read token may read.
const (
	// ReadSources is the fleet's sources with their status and last-seen time, and the ECS tasks.
	ReadSources = "sources"
	// ReadDeployments is the deployment windows, without who opened them or their notes, and whether one
	// has settled; a reader may also wait for one to close.
	ReadDeployments = "deployments"
	// ReadHistory is the metrics themselves, now and back through the rollups: each host's charts over any
	// window, the series of any metric, a source's metric names and its containers.
	ReadHistory = "history"
	// ReadAlarms is the alarms now and their recent history, with the silences on them, never who gets
	// the email or who made a silence.
	ReadAlarms = "alarms"
)

// ReadScopes lists every scope a read token may hold.
var ReadScopes = []string{ReadSources, ReadDeployments, ReadHistory, ReadAlarms}

// targetRE is a deployment target, as the deployments API takes it.
var targetRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}$`)

// ReadToken is held by a script or another system that only reads: what it may read is its Scopes, and
// Targets, when not empty, keeps its deployments to those targets. Groups, when not empty, keeps what it
// reads of sources (the fleet, history and alarms) to the sources in those groups, and keeps it from the
// ECS tasks and services, which belong to no group. It lives in a table of its own, so no push or deploy
// path ever finds it.
type ReadToken struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Created int64    `json:"created"`
	Scopes  []string `json:"scopes"`
	Targets []string `json:"targets"`
	Groups  []string `json:"groups"`
}

// May says whether the token holds scope.
func (t ReadToken) May(scope string) bool { return slices.Contains(t.Scopes, scope) }

// MayTarget says whether the token may read the deployments of target.
func (t ReadToken) MayTarget(target string) bool {
	return t.May(ReadDeployments) && (len(t.Targets) == 0 || slices.Contains(t.Targets, target))
}

// MayGroup says whether the token may read the sources of group: any group when it names none, and no
// source outside a group when it does.
func (t ReadToken) MayGroup(group string) bool {
	return len(t.Groups) == 0 || (group != "" && slices.Contains(t.Groups, group))
}

// CreateReadToken makes a read-only token, prefixed wtr_, and returns it once with its id. With no scopes
// it reads sources, as every read token did before scopes; targets are allowed only with deployments.
// Groups, when given, keep it to those groups' sources.
func (s *Service) CreateReadToken(actor, name string, scopes, targets, groups []string) (string, string, error) {
	if err := validName("name", name); err != nil {
		return "", "", err
	}
	if len(scopes) == 0 {
		scopes = []string{ReadSources}
	}
	var keep []string
	for _, sc := range ReadScopes {
		if slices.Contains(scopes, sc) {
			keep = append(keep, sc)
		}
	}
	for _, sc := range scopes {
		if !slices.Contains(ReadScopes, sc) {
			return "", "", fmt.Errorf("scope %q: a read token may read %s", sc, strings.Join(ReadScopes, ", "))
		}
	}
	if len(targets) > 0 && !slices.Contains(keep, ReadDeployments) {
		return "", "", errors.New("targets limit deployments: give the deployments scope too")
	}
	if len(targets) > 50 {
		return "", "", errors.New("a read token may name at most 50 targets")
	}
	for _, tg := range targets {
		if !targetRE.MatchString(tg) {
			return "", "", fmt.Errorf("target %q must be 1 to 100 lower-case letters, digits, dots, dashes or underscores", tg)
		}
	}
	targets = slices.Compact(slices.Sorted(slices.Values(targets)))
	if len(groups) > 50 {
		return "", "", errors.New("a read token may name at most 50 groups")
	}
	for _, g := range groups {
		if err := validName("group", g); err != nil {
			return "", "", fmt.Errorf("group %q: %w", g, err)
		}
		// A token kept to groups never sees ECS tasks, and the computers group holds the task agents.
		if g == ComputersGroup {
			return "", "", fmt.Errorf("group %q holds ECS task agents, which a read token kept to groups never reads", g)
		}
	}
	groups = slices.Compact(slices.Sorted(slices.Values(groups)))
	token, h := secret("wtr_" + s.tag())
	id := shortID()
	if _, err := s.DB.Exec(`INSERT INTO read_tokens (id, hash, name, created_by, created, scopes, targets, groups) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		id, h, name, actor, s.now().Unix(), strings.Join(keep, ","), strings.Join(targets, ","), strings.Join(groups, ",")); err != nil {
		return "", "", err
	}
	detail := id + " " + name + " reads " + strings.Join(keep, ", ")
	if len(targets) > 0 {
		detail += " of " + strings.Join(targets, ", ")
	}
	if len(groups) > 0 {
		detail += " in groups " + strings.Join(groups, ", ")
	}
	s.Audit(actor, "read token", detail)
	return token, id, nil
}

func split(v string) []string {
	if v == "" {
		return nil
	}
	return strings.Split(v, ",")
}

// CheckReadToken returns the live read token token is, or ErrInvalid.
func (s *Service) CheckReadToken(token string) (ReadToken, error) {
	var t ReadToken
	var scopes, targets, groups string
	err := s.DB.QueryRow(`SELECT id, name, created, scopes, targets, groups FROM read_tokens WHERE hash = ? AND revoked IS NULL`, hash(token)).
		Scan(&t.ID, &t.Name, &t.Created, &scopes, &targets, &groups)
	if errors.Is(err, sql.ErrNoRows) {
		return ReadToken{}, ErrInvalid
	}
	t.Scopes, t.Targets, t.Groups = split(scopes), split(targets), split(groups)
	return t, err
}

func (s *Service) readTokens() ([]Token, error) {
	rows, err := s.DB.Query(`SELECT id, name, created, revoked IS NOT NULL, scopes, targets, groups FROM read_tokens ORDER BY created DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Token
	for rows.Next() {
		t := Token{Kind: "read"}
		var scopes, targets, groups string
		if err := rows.Scan(&t.ID, &t.Source, &t.Created, &t.Revoked, &scopes, &targets, &groups); err != nil {
			return nil, err
		}
		t.Scopes, t.Targets, t.Groups = split(scopes), split(targets), split(groups)
		out = append(out, t)
	}
	return out, rows.Err()
}
