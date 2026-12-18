package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// LiveHeartbeat is how often an idle live stream gets a comment line, which also re-checks the session so
// a signed-out or expired viewer stops receiving.
const LiveHeartbeat = 15 * time.Second

// liveStream sends a source's recent points, then each new one, as server-sent events.
func (s *Server) liveStream(w http.ResponseWriter, r *http.Request) {
	if s.Live == nil {
		http.Error(w, "live view not enabled", http.StatusNotFound)
		return
	}
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	backlog, points, cancel := s.Live.Subscribe(r.PathValue("source"))
	defer cancel()

	send := func(event string, v any) error {
		data, err := json.Marshal(v)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data); err != nil {
			return err
		}
		return rc.Flush()
	}
	if err := send("backlog", backlog); err != nil {
		return
	}
	every := LiveHeartbeat
	if s.Heartbeat > 0 {
		every = s.Heartbeat
	}
	heartbeat := time.NewTicker(every)
	defer heartbeat.Stop()
	cookie, _ := r.Cookie(sessionCookie)
	for {
		select {
		case <-r.Context().Done():
			return
		case p := <-points:
			if err := send("point", p); err != nil {
				return
			}
		case <-heartbeat.C:
			if cookie == nil {
				return
			}
			if _, err := s.Auth.Session(cookie.Value); err != nil {
				fmt.Fprint(w, "event: signedout\ndata: {}\n\n")
				rc.Flush()
				return
			}
			if _, err := fmt.Fprint(w, ": heartbeat\n\n"); err != nil || rc.Flush() != nil {
				return
			}
		}
	}
}
