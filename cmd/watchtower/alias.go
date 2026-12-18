package main

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Aliases are other names the collector answers on, such as its old name while it moves to a new one. The
// collector gets a certificate for each, so agents and API clients that still use an alias keep working
// unchanged: they send a token and no Origin, which every check accepts on any name. People are sent on:
// a browser opening a page on an alias is redirected to --origin, where sign-in and passkeys work, since
// those are bound to the origin. Nothing else is redirected, because a client drops its Authorization
// header when a redirect changes the host.
//
// Each hour the log says how many requests reached each alias and on which paths, zero included, so a move
// can show that nothing uses the old name any more before the name is given up.

// aliasHosts lowercases the --acme-alias list and drops the collector's own name.
func aliasHosts(list, own string) []string {
	var out []string
	for _, h := range commaList(list) {
		h = strings.ToLower(strings.TrimSuffix(h, "."))
		if h != strings.ToLower(own) && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	return out
}

// aliasCounts counts requests on each alias by the first two segments of their path.
type aliasCounts struct {
	mu    sync.Mutex
	hosts []string
	by    map[string]map[string]int
}

func newAliasCounts(hosts []string) *aliasCounts {
	a := &aliasCounts{hosts: hosts, by: map[string]map[string]int{}}
	for _, h := range hosts {
		a.by[h] = map[string]int{}
	}
	return a
}

func (a *aliasCounts) add(host, path string) {
	segs := strings.SplitN(strings.TrimPrefix(path, "/"), "/", 3)
	key := "/" + strings.Join(segs[:min(2, len(segs))], "/")
	a.mu.Lock()
	a.by[host][key]++
	a.mu.Unlock()
}

// take returns each alias's total and its paths since the last take, and starts again from zero.
func (a *aliasCounts) take() map[string]map[string]int {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := a.by
	a.by = map[string]map[string]int{}
	for _, h := range a.hosts {
		a.by[h] = map[string]int{}
	}
	return out
}

// requestHost is the request's host without its port, lowercased.
func requestHost(r *http.Request) string {
	h := r.Host
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.ToLower(strings.TrimSuffix(h, "."))
}

// isPageLoad is a browser opening a page: a GET or HEAD that asks for HTML, outside the API.
func isPageLoad(r *http.Request) bool {
	return (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
		strings.Contains(r.Header.Get("Accept"), "text/html") && !strings.HasPrefix(r.URL.Path, "/api/")
}

// withAliases counts each request on an alias and sends a browser's page load there to the origin.
func withAliases(next http.Handler, origin string, counts *aliasCounts) http.Handler {
	if counts == nil || len(counts.hosts) == 0 {
		return next
	}
	origin = strings.TrimSuffix(origin, "/")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := requestHost(r)
		if !slices.Contains(counts.hosts, host) {
			next.ServeHTTP(w, r)
			return
		}
		counts.add(host, r.URL.Path)
		if isPageLoad(r) {
			http.Redirect(w, r, origin+r.URL.RequestURI(), http.StatusPermanentRedirect)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// reportAliases logs each alias's requests every interval, zero included.
func reportAliases(ctx context.Context, logger *slog.Logger, every time.Duration, counts *aliasCounts) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		for host, paths := range counts.take() {
			total := 0
			keys := make([]string, 0, len(paths))
			for p, n := range paths {
				total += n
				keys = append(keys, p)
			}
			sort.Strings(keys)
			args := []any{"host", host, "requests", total, "every", every.String()}
			for _, p := range keys {
				args = append(args, "path:"+p, paths[p])
			}
			logger.Info("alias requests", args...)
		}
	}
}
