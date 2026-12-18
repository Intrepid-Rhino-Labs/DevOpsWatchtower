// Package sso signs people in through an OpenID Connect provider named by its issuer URL: the
// authorization code flow with PKCE (S256), a nonce, and ID tokens checked against the provider's published
// keys. DevOpsWatchtower keeps its own accounts; a provider identity (issuer and subject) only ever stands for an
// account its owner linked while signed in. Nothing here is tied to one provider.
package sso

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// FlowTTL is how long a person has between leaving for the provider and coming back.
const FlowTTL = 10 * time.Minute

// maxFlows caps the flows held at once, so unanswered starts cannot fill memory.
const maxFlows = 10000

// Silent says when an unauthenticated visit to the dashboard first tries the provider with prompt=none.
type Silent string

const (
	// SilentLinked tries only in a browser that has linked an account or signed in with the provider before.
	SilentLinked Silent = "linked"
	// SilentAlways tries in every browser.
	SilentAlways Silent = "always"
	// SilentOff never tries; people press the provider's button on the sign-in page.
	SilentOff Silent = "off"
)

// Config is one provider. Issuer, ClientID, ClientSecret and RedirectURL are required.
type Config struct {
	// Issuer is the provider's issuer URL; discovery is at Issuer + /.well-known/openid-configuration.
	Issuer       string
	ClientID     string
	ClientSecret string
	// RedirectURL is the collector's callback, <origin>/auth/sso/callback, registered with the provider.
	RedirectURL string
	// Name is what the sign-in page calls the provider ("Sign in with <Name>").
	Name string
	// SecondFactor refuses a sign-in whose ID token does not show a second factor (see SecondFactorACR).
	SecondFactor bool
	// SecondFactorACR, when set, are the acr values that show a second factor. When empty, an amr that
	// holds "mfa" (RFC 8176) shows one.
	SecondFactorACR []string
	Silent          Silent
	// HTTPClient calls the provider; nil means one with a 10-second timeout.
	HTTPClient *http.Client
}

// Purpose is what a flow is for.
type Purpose int

const (
	SignIn Purpose = iota
	Link
)

// Flow is one trip to the provider and back: what it is for, and what the callback must match.
type Flow struct {
	Purpose Purpose
	// Person is who asked to link; 0 for a sign-in.
	Person int64
	// Next is the dashboard path to return to after a sign-in.
	Next string
	// Silent marks a prompt=none attempt, whose failure is quiet.
	Silent   bool
	nonce    string
	verifier string
	expires  time.Time
}

// Identity is who the provider says signed in.
type Identity struct {
	Issuer  string
	Subject string
	Email   string
	// SecondFactor says whether the ID token shows a second factor.
	SecondFactor bool
}

var (
	// ErrUnavailable: the provider's discovery document could not be read.
	ErrUnavailable = errors.New("the sign-in provider did not answer")
	// ErrToken: the code exchange failed, or the ID token is not valid for this client and flow.
	ErrToken = errors.New("the sign-in provider's answer was not accepted")
)

// Client talks to one provider and holds the flows in progress. It reads discovery on first use and again
// after a failure, so a provider that is down when the collector starts does not stop it.
type Client struct {
	cfg  Config
	http *http.Client

	mu       sync.Mutex
	provider *oidc.Provider
	flows    map[string]Flow
	now      func() time.Time
}

// New checks c and returns a client. It makes no network call.
func New(c Config) (*Client, error) {
	if c.Issuer == "" || c.ClientID == "" || c.ClientSecret == "" || c.RedirectURL == "" {
		return nil, errors.New("sso: issuer, client id, client secret and redirect URL are all required")
	}
	u, err := url.Parse(c.Issuer)
	if err != nil || u.Host == "" || (u.Scheme != "https" && !loopback(u.Hostname())) {
		return nil, fmt.Errorf("sso: issuer %q must be an https URL", c.Issuer)
	}
	switch c.Silent {
	case "":
		c.Silent = SilentLinked
	case SilentLinked, SilentAlways, SilentOff:
	default:
		return nil, fmt.Errorf("sso: silent sign-in must be linked, always or off, not %q", c.Silent)
	}
	if c.Name == "" {
		c.Name = u.Hostname()
	}
	hc := c.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	return &Client{cfg: c, http: hc, flows: map[string]Flow{}, now: time.Now}, nil
}

func loopback(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

// Name is the provider's name for people.
func (c *Client) Name() string { return c.cfg.Name }

// Issuer is the configured issuer URL.
func (c *Client) Issuer() string { return c.cfg.Issuer }

// TrySilent says whether an unauthenticated visit tries prompt=none, given whether the browser has linked
// or signed in with the provider before.
func (c *Client) TrySilent(linkedBefore bool) bool {
	return c.cfg.Silent == SilentAlways || (c.cfg.Silent == SilentLinked && linkedBefore)
}

func (c *Client) ctx(ctx context.Context) context.Context {
	return oidc.ClientContext(context.WithValue(ctx, oauth2.HTTPClient, c.http), c.http)
}

func (c *Client) discover(ctx context.Context) (*oidc.Provider, error) {
	c.mu.Lock()
	p := c.provider
	c.mu.Unlock()
	if p != nil {
		return p, nil
	}
	// The provider's key set keeps this context's client for later key fetches, not its deadline.
	p, err := oidc.NewProvider(c.ctx(context.WithoutCancel(ctx)), c.cfg.Issuer)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	c.mu.Lock()
	c.provider = p
	c.mu.Unlock()
	return p, nil
}

func (c *Client) oauth(p *oidc.Provider) *oauth2.Config {
	ep := p.Endpoint()
	ep.AuthStyle = oauth2.AuthStyleInHeader // client_secret_basic
	return &oauth2.Config{ClientID: c.cfg.ClientID, ClientSecret: c.cfg.ClientSecret, RedirectURL: c.cfg.RedirectURL,
		Endpoint: ep, Scopes: []string{oidc.ScopeOpenID, "email"}}
}

func random() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// Begin starts a flow and returns its state, which the caller binds to the browser (a cookie), and the
// provider URL to send the browser to.
func (c *Client) Begin(ctx context.Context, f Flow) (state, authURL string, err error) {
	p, err := c.discover(ctx)
	if err != nil {
		return "", "", err
	}
	state, f.nonce, f.verifier = random(), random(), oauth2.GenerateVerifier()
	now := c.now()
	f.expires = now.Add(FlowTTL)
	c.mu.Lock()
	for k, v := range c.flows {
		if now.After(v.expires) {
			delete(c.flows, k)
		}
	}
	if len(c.flows) >= maxFlows {
		c.mu.Unlock()
		return "", "", errors.New("sso: too many sign-ins in progress; try again in a few minutes")
	}
	c.flows[state] = f
	c.mu.Unlock()
	opts := []oauth2.AuthCodeOption{oidc.Nonce(f.nonce), oauth2.S256ChallengeOption(f.verifier)}
	if f.Silent {
		opts = append(opts, oauth2.SetAuthURLParam("prompt", "none"))
	}
	return state, c.oauth(p).AuthCodeURL(state, opts...), nil
}

// Take removes and returns the flow a state belongs to; false when it is unknown or expired. A state works
// once.
func (c *Client) Take(state string) (Flow, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f, ok := c.flows[state]
	delete(c.flows, state)
	if !ok || c.now().After(f.expires) {
		return Flow{}, false
	}
	return f, true
}

// Finish trades the code for tokens, with the flow's PKCE verifier, and checks the ID token: its
// signature against the provider's keys, its issuer, audience, authorized party and expiry, and the flow's nonce.
func (c *Client) Finish(ctx context.Context, f Flow, code string) (Identity, error) {
	if code == "" {
		return Identity{}, fmt.Errorf("%w: no code", ErrToken)
	}
	p, err := c.discover(ctx)
	if err != nil {
		return Identity{}, err
	}
	ctx = c.ctx(ctx)
	tok, err := c.oauth(p).Exchange(ctx, code, oauth2.VerifierOption(f.verifier))
	if err != nil {
		return Identity{}, fmt.Errorf("%w: code exchange: %v", ErrToken, err)
	}
	raw, ok := tok.Extra("id_token").(string)
	if !ok || raw == "" {
		return Identity{}, fmt.Errorf("%w: no ID token", ErrToken)
	}
	idt, err := p.Verifier(&oidc.Config{ClientID: c.cfg.ClientID, Now: c.now}).Verify(ctx, raw)
	if err != nil {
		return Identity{}, fmt.Errorf("%w: %v", ErrToken, err)
	}
	if f.nonce == "" || idt.Nonce != f.nonce {
		return Identity{}, fmt.Errorf("%w: nonce does not match", ErrToken)
	}
	var claims struct {
		Email string   `json:"email"`
		ACR   string   `json:"acr"`
		AMR   []string `json:"amr"`
		AZP   string   `json:"azp"`
	}
	if err := idt.Claims(&claims); err != nil {
		return Identity{}, fmt.Errorf("%w: claims: %v", ErrToken, err)
	}
	// go-oidc checks only that the client is among the audiences. A token issued to another client
	// names that client as its authorized party, so any azp must be this client, and a token for
	// several audiences must name one.
	if (claims.AZP != "" || len(idt.Audience) > 1) && claims.AZP != c.cfg.ClientID {
		return Identity{}, fmt.Errorf("%w: issued to another client", ErrToken)
	}
	if idt.Subject == "" {
		return Identity{}, fmt.Errorf("%w: no subject", ErrToken)
	}
	return Identity{Issuer: idt.Issuer, Subject: idt.Subject, Email: strings.ToLower(claims.Email),
		SecondFactor: c.secondFactor(claims.ACR, claims.AMR)}, nil
}

func (c *Client) secondFactor(acr string, amr []string) bool {
	if len(c.cfg.SecondFactorACR) > 0 {
		return slices.Contains(c.cfg.SecondFactorACR, acr)
	}
	return slices.Contains(amr, "mfa")
}

// NeedsSecondFactor says whether a sign-in must show a second factor.
func (c *Client) NeedsSecondFactor() bool { return c.cfg.SecondFactor }
