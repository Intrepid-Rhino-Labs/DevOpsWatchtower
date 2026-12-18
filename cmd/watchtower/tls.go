package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"path/filepath"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/api"
)

// tlsConfig is how the collector serves HTTPS, or nil for plain HTTP. With --acme-domain it gets and renews
// its own certificate from an ACME CA through the TLS-ALPN-01 challenge, which arrives on the same port as
// everything else, so port 443 is the only port it needs open. Certificates are cached in the data
// directory, so a restart does not ask the CA again.
//
// With --status-domain it also gets one for each status page's subdomain, the first time it is visited,
// but only for an address a page has taken (known), so nobody can make the collector ask the CA for names
// at will.
func (c config) tlsConfig(known func(slug string) bool) (*tls.Config, error) {
	switch {
	case c.acmeDomain != "" && c.tlsCert != "":
		return nil, errors.New("--acme-domain and --tls-cert are exclusive")
	case c.acmeDomain != "":
		m := &autocert.Manager{
			Prompt:     autocert.AcceptTOS,
			HostPolicy: c.hostPolicy(known),
			Cache:      autocert.DirCache(c.acmeCacheDir()),
			Email:      c.acmeEmail,
		}
		if c.acmeDirectory != "" {
			m.Client = &acme.Client{DirectoryURL: c.acmeDirectory}
		}
		cfg := m.TLSConfig()
		cfg.MinVersion = tls.VersionTLS12
		return cfg, nil
	case c.tlsCert != "":
		cert, err := tls.LoadX509KeyPair(c.tlsCert, c.tlsKey)
		if err != nil {
			return nil, err
		}
		return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12, NextProtos: []string{"h2", "http/1.1"}}, nil
	}
	return nil, nil
}

// acmeCacheDir keeps each CA's certificates apart. autocert keys its cache by name only, so one shared
// directory would keep serving a staging certificate after a switch to production, or the reverse.
func (c config) acmeCacheDir() string {
	if c.acmeDirectory == "" {
		return filepath.Join(c.dataDir, "acme", "production")
	}
	sum := sha256.Sum256([]byte(c.acmeDirectory))
	return filepath.Join(c.dataDir, "acme", hex.EncodeToString(sum[:8]))
}

// hostPolicy allows the collector's own name, its aliases (alias.go), and a status subdomain whose address
// a page has taken.
func (c config) hostPolicy(known func(string) bool) autocert.HostPolicy {
	own := autocert.HostWhitelist(append([]string{c.acmeDomain}, aliasHosts(c.acmeAliases, c.acmeDomain)...)...)
	return func(ctx context.Context, host string) error {
		err := own(ctx, host)
		if err == nil {
			return nil
		}
		if slug := api.StatusHost(host, c.statusDomain); slug != "" && known != nil && known(slug) {
			return nil
		}
		return err
	}
}
