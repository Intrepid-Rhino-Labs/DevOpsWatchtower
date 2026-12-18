// Package ssotest is a stand-in OpenID Connect provider for tests and the dev server: discovery, a JWKS
// with one ES256 key, an authorize endpoint that answers at once for whoever the test says is signed in,
// and a token endpoint that checks client_secret_basic, the redirect URI and the PKCE verifier.
package ssotest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// Provider is the stand-in. Change its fields under Lock, or before the flow starts.
type Provider struct {
	sync.Mutex
	URL          string
	ClientID     string
	ClientSecret string
	// Subject is who is signed in at the provider; "" means nobody, so prompt=none answers login_required.
	// A browser that opened /login has its own session, which wins over Subject and AMR.
	Subject string
	Email   string
	ACR     string
	AMR     []string
	// Tamper, when set, edits each ID token's claims before signing, to make bad tokens.
	Tamper func(claims map[string]any)
	// WrongKey signs ID tokens with a key the JWKS does not publish, under the published key's id.
	WrongKey bool
	// Authorizations are the query strings of every authorize request, in order.
	Authorizations []url.Values
	// Exchanges counts codes traded, and PKCEFailures the trades refused for a wrong verifier.
	Exchanges, PKCEFailures int

	server *httptest.Server
	key    *ecdsa.PrivateKey
	codes  map[string]grant
}

type grant struct {
	sub, email, acr, nonce, challenge, redirect string
	amr                                         []string
}

// Start runs a stand-in on a loopback address for a client with id and secret.
func Start(clientID, clientSecret string) *Provider {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	p := &Provider{ClientID: clientID, ClientSecret: clientSecret, key: key, codes: map[string]grant{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", p.discovery)
	mux.HandleFunc("GET /jwks", p.jwks)
	mux.HandleFunc("GET /authorize", p.authorize)
	mux.HandleFunc("GET /login", login)
	mux.HandleFunc("POST /token", p.token)
	p.server = httptest.NewServer(mux)
	p.URL = p.server.URL
	return p
}

// Close stops the stand-in; a client then finds the provider down.
func (p *Provider) Close() { p.server.Close() }

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (p *Provider) discovery(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{
		"issuer": p.URL, "authorization_endpoint": p.URL + "/authorize", "token_endpoint": p.URL + "/token",
		"jwks_uri": p.URL + "/jwks", "response_types_supported": []string{"code"}, "subject_types_supported": []string{"public"},
		"id_token_signing_alg_values_supported": []string{"ES256"}, "code_challenge_methods_supported": []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"client_secret_basic"}, "scopes_supported": []string{"openid", "email"},
	})
}

func (p *Provider) jwks(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &p.key.PublicKey, KeyID: "k1", Algorithm: "ES256", Use: "sig"}}})
}

func random() string {
	var b [24]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// login signs this browser in at the stand-in as ?sub=, with ?amr= (comma-separated), as a provider's own
// session would; the browser tests use it so that parallel tests do not share one person.
func login(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: "standin_sub", Value: r.URL.Query().Get("sub"), Path: "/", HttpOnly: true})
	http.SetCookie(w, &http.Cookie{Name: "standin_amr", Value: r.URL.Query().Get("amr"), Path: "/", HttpOnly: true})
	io.WriteString(w, "signed in at the stand-in provider\n")
}

func (p *Provider) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p.Lock()
	defer p.Unlock()
	subject, amr := p.Subject, p.AMR
	if c, err := r.Cookie("standin_sub"); err == nil && c.Value != "" {
		subject, amr = c.Value, nil
		if a, err := r.Cookie("standin_amr"); err == nil && a.Value != "" {
			amr = strings.Split(a.Value, ",")
		}
	}
	p.Authorizations = append(p.Authorizations, q)
	back, err := url.Parse(q.Get("redirect_uri"))
	if err != nil || q.Get("client_id") != p.ClientID {
		http.Error(w, "unknown client", http.StatusBadRequest)
		return
	}
	out := url.Values{"state": {q.Get("state")}}
	switch {
	case q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "":
		out.Set("error", "invalid_request")
	case subject == "" && q.Get("prompt") == "none":
		out.Set("error", "login_required")
	case subject == "":
		out.Set("error", "access_denied")
	default:
		code := random()
		p.codes[code] = grant{sub: subject, email: p.Email, acr: p.ACR, amr: amr, nonce: q.Get("nonce"),
			challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri")}
		out.Set("code", code)
	}
	back.RawQuery = out.Encode()
	http.Redirect(w, r, back.String(), http.StatusFound)
}

func (p *Provider) token(w http.ResponseWriter, r *http.Request) {
	id, secret, ok := r.BasicAuth()
	p.Lock()
	defer p.Unlock()
	if !ok || id != p.ClientID || secret != p.ClientSecret {
		w.WriteHeader(http.StatusUnauthorized)
		writeJSON(w, map[string]string{"error": "invalid_client"})
		return
	}
	g, found := p.codes[r.FormValue("code")]
	delete(p.codes, r.FormValue("code"))
	sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
	switch {
	case !found || r.FormValue("grant_type") != "authorization_code" || r.FormValue("redirect_uri") != g.redirect:
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]string{"error": "invalid_grant"})
		return
	case base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge:
		p.PKCEFailures++
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]string{"error": "invalid_grant", "error_description": "PKCE verifier does not match"})
		return
	}
	p.Exchanges++
	now := time.Now()
	claims := map[string]any{"iss": p.URL, "aud": p.ClientID, "sub": g.sub, "iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(),
		"auth_time": now.Unix(), "nonce": g.nonce, "email": g.email, "email_verified": true}
	if g.acr != "" {
		claims["acr"] = g.acr
	}
	if g.amr != nil {
		claims["amr"] = g.amr
	}
	if p.Tamper != nil {
		p.Tamper(claims)
	}
	writeJSON(w, map[string]any{"access_token": random(), "token_type": "Bearer", "expires_in": 600, "id_token": p.sign(claims, p.WrongKey)})
}

// sign makes a compact ES256 JWT with the stand-in's key, or with a new one when wrong is true.
func (p *Provider) sign(claims map[string]any, wrong bool) string {
	key := p.key
	if wrong {
		var err error
		if key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
			panic(err)
		}
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: jose.JSONWebKey{Key: key, KeyID: "k1"}},
		(&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		panic(err)
	}
	payload, _ := json.Marshal(claims)
	jws, err := signer.Sign(payload)
	if err != nil {
		panic(err)
	}
	s, err := jws.CompactSerialize()
	if err != nil {
		panic(err)
	}
	return s
}
