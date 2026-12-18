package main

import (
	"context"
	"crypto/tls"
	"slices"
	"strings"
	"testing"
)

func TestACMEServesTheChallengeOnTheSamePort(t *testing.T) {
	// A CA that refuses connections: nothing here may depend on reaching one.
	cfg, err := config{acmeDomain: "watch.example.com", dataDir: t.TempDir(), acmeDirectory: "http://127.0.0.1:1/dir"}.tlsConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(cfg.NextProtos, "acme-tls/1") || !slices.Contains(cfg.NextProtos, "h2") {
		t.Errorf("NextProtos %v: TLS-ALPN-01 needs acme-tls/1, and agents need h2", cfg.NextProtos)
	}
	if cfg.MinVersion != tls.VersionTLS12 {
		t.Errorf("MinVersion %x", cfg.MinVersion)
	}
	// Another name is refused before any request reaches the CA.
	if _, err := cfg.GetCertificate(&tls.ClientHelloInfo{ServerName: "other.example.com"}); err == nil ||
		!strings.Contains(err.Error(), "HostWhitelist") {
		t.Errorf("a name the collector does not serve must be refused by the host policy, got %v", err)
	}
}

func TestACMEAndAFixedCertificateAreExclusive(t *testing.T) {
	if _, err := (config{acmeDomain: "a.example.com", tlsCert: "c.pem", tlsKey: "k.pem"}).tlsConfig(nil); err == nil {
		t.Error("both were accepted")
	}
}

func TestPlainHTTPWithoutEither(t *testing.T) {
	cfg, err := config{}.tlsConfig(nil)
	if err != nil || cfg != nil {
		t.Errorf("got %v, %v; want no TLS", cfg, err)
	}
}

func TestEachCAHasItsOwnCertificateCache(t *testing.T) {
	prod := config{dataDir: "/d"}.acmeCacheDir()
	staging := config{dataDir: "/d", acmeDirectory: "https://acme-staging-v02.api.letsencrypt.org/directory"}.acmeCacheDir()
	other := config{dataDir: "/d", acmeDirectory: "https://ca.example.com/directory"}.acmeCacheDir()
	if prod == staging || staging == other || prod == other {
		t.Errorf("caches shared: %s %s %s", prod, staging, other)
	}
	if prod != "/d/acme/production" {
		t.Errorf("production cache %s", prod)
	}
}

// A certificate is asked for the collector's own name and for a status page's subdomain whose address a
// page has taken, and for nothing else.
func TestHostPolicy(t *testing.T) {
	c := config{acmeDomain: "watch.example.com", statusDomain: "watch.example.com"}
	policy := c.hostPolicy(func(slug string) bool { return slug == "acme" })
	ctx := context.Background()
	for host, want := range map[string]bool{"watch.example.com": true, "acme.watch.example.com": true, "other.watch.example.com": false,
		"a.acme.watch.example.com": false, "evil.com": false, "acme.watch.example.com.evil.com": false} {
		if got := policy(ctx, host) == nil; got != want {
			t.Errorf("%s: allowed %v", host, got)
		}
	}
}
