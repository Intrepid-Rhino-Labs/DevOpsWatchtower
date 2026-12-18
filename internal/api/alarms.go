package api

import (
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/alarm"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
)

// alarms answers the alarms page: current alarms, recent history, the rules (read-only) and silences.
func (s *Server) alarms(w http.ResponseWriter, r *http.Request) {
	if s.Alarms == nil {
		writeJSON(w, map[string]any{"alarms": []any{}, "history": []any{}, "rules": []any{}, "silences": []any{}})
		return
	}
	current, err := s.Alarms.Current()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	history, err := s.Alarms.History(100)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	silences, err := s.Alarms.Silences()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if readToken(r) != nil {
		s.alarmsForToken(w, r, current, history, silences)
		return
	}
	recipients := map[string][]alarm.Recipient{}
	for _, kind := range []string{alarm.MailAlarms, alarm.MailDeployStart, alarm.MailDeployEnd} {
		rs, err := s.Alarms.Recipients(kind)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		recipients[kind] = append([]alarm.Recipient{}, rs...)
	}
	writeJSON(w, map[string]any{"alarms": current, "history": history, "rules": s.Alarms.Rules.Rules, "silences": silences,
		"recipients": recipients})
}

// tokenSilence is a silence as a read token sees it: not who made it.
type tokenSilence struct {
	ID     int64  `json:"id"`
	Rule   string `json:"rule"`
	Source string `json:"source"`
	Until  int64  `json:"until"`
	Reason string `json:"reason"`
}

// alarmsForToken answers a read token holding alarms: never who gets the email or who made a silence. A
// token kept to groups gets only the alarms, history and silences of its groups' sources (a silence on
// every source, "*", is not one of them), and no rules: a rule may name other groups and their sources in
// its match and groups, and leaving them out is safer than rewriting them. Its history is the newest 100
// entries of the whole fleet's, kept to its sources, so it may hold fewer.
func (s *Server) alarmsForToken(w http.ResponseWriter, r *http.Request, current []alarm.Alarm, history []alarm.HistoryEntry, silences []alarm.Silence) {
	rules := s.Alarms.Rules.Rules
	if groupLimited(r) != nil {
		may := s.sourceFilter(r)
		current = slices.DeleteFunc(current, func(a alarm.Alarm) bool { return !may(a.Source) })
		history = slices.DeleteFunc(history, func(h alarm.HistoryEntry) bool { return !may(h.Source) })
		silences = slices.DeleteFunc(silences, func(si alarm.Silence) bool { return !may(si.Source) })
		rules = nil
	}
	quiet := make([]tokenSilence, 0, len(silences))
	for _, si := range silences {
		quiet = append(quiet, tokenSilence{ID: si.ID, Rule: si.Rule, Source: si.Source, Until: si.Until, Reason: si.Reason})
	}
	writeJSON(w, map[string]any{"alarms": orEmpty(current), "history": orEmpty(history), "rules": orEmpty(rules), "silences": quiet})
}

func orEmpty[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}

// myMail answers and changes the signed-in person's own choices of email.
func (s *Server) myMail(w http.ResponseWriter, r *http.Request) {
	p := person(r)
	if r.Method == http.MethodPut {
		var m auth.Mail
		if err := readJSON(r, &m); err != nil {
			http.Error(w, `want {"alarms": bool, "deploy_start": bool, "deploy_end": bool}`, http.StatusBadRequest)
			return
		}
		if err := s.Auth.SetMailChoices(p, m); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	m, err := s.Auth.MailChoices(p)
	respond(w, m, err)
}

func (s *Server) newSilence(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Rule   string `json:"rule"`
		Source string `json:"source"`
		For    string `json:"for"`
		Reason string `json:"reason"`
	}
	if err := readJSON(r, &body); err != nil || s.Alarms == nil {
		http.Error(w, `want {"rule": ..., "source": ..., "for": "2h", "reason": ...}`, http.StatusBadRequest)
		return
	}
	d, err := time.ParseDuration(body.For)
	if err != nil || d <= 0 || d > 30*24*time.Hour {
		http.Error(w, "for must be a duration up to 720h", http.StatusBadRequest)
		return
	}
	id, err := s.Alarms.Silence(person(r).Email, body.Rule, body.Source, s.now().Add(d), body.Reason)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"id": id})
}

func (s *Server) endSilence(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || s.Alarms == nil {
		http.Error(w, "bad silence id", http.StatusBadRequest)
		return
	}
	if err := s.Alarms.EndSilence(person(r).Email, id); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	writeJSON(w, map[string]string{"status": "ended"})
}
