package api_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/push"
)

func do(t *testing.T, c *http.Client, method, u, origin string, body any) (int, string) {
	t.Helper()
	var r io.Reader
	if s, ok := body.(string); ok {
		r = strings.NewReader(s)
	} else if body != nil {
		data, _ := json.Marshal(body)
		r = bytes.NewReader(data)
	}
	req, _ := http.NewRequest(method, u, r)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if s, ok := body.(string); ok && strings.Contains(s, "=") {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(data)
}

// browser is a client with a cookie jar that does not follow redirects and sends no Origin by itself.
func browser() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func TestIngestNeedsATokenForItsOwnSourceAndRevocationIsImmediate(t *testing.T) {
	h, _ := newHarness(t)
	c := push.NewClient(h.URL)
	if _, err := c.Push(context.Background(), "web-1", "s", [][]byte{encodedBatch(t, 1, 1)}); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("push without a token: %v", err)
	}
	c.Token = h.Token(t, "web-1")
	if _, err := c.Push(context.Background(), "web-2", "s", [][]byte{encodedBatch(t, 1, 1)}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("push for another source: %v", err)
	}
	if _, err := c.Push(context.Background(), "web-1", "s", [][]byte{encodedBatch(t, 1, 1)}); err != nil {
		t.Fatal(err)
	}

	admin := h.SignIn(t, "admin@example.com", auth.Admin)
	_, list := do(t, admin, "GET", h.URL+"/api/v1/admin/tokens", "", nil)
	id := regexp.MustCompile(`"id":"([0-9a-f]+)"`).FindStringSubmatch(list)[1]
	if code, body := do(t, admin, "POST", h.URL+"/api/v1/admin/tokens/"+id+"/revoke", "", nil); code != 200 {
		t.Fatalf("revoke: %d %s", code, body)
	}
	if _, err := c.Push(context.Background(), "web-1", "s", [][]byte{encodedBatch(t, 2, 1)}); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("push right after revocation: %v", err)
	}
}

func TestSessionsRolesAndOrigin(t *testing.T) {
	h, _ := newHarness(t)
	if code, _ := do(t, browser(), "GET", h.URL+"/api/v1/sources", "", nil); code != http.StatusUnauthorized {
		t.Errorf("sources without a session: %d", code)
	}
	viewer := h.SignIn(t, "v@example.com", auth.Viewer)
	if code, _ := do(t, viewer, "GET", h.URL+"/api/v1/sources", "", nil); code != 200 {
		t.Errorf("viewer reading sources: %d", code)
	}
	if code, _ := do(t, viewer, "GET", h.URL+"/api/v1/admin/tokens", "", nil); code != http.StatusForbidden {
		t.Errorf("viewer reading tokens: %d", code)
	}
	admin := h.SignIn(t, "a@example.com", auth.Admin)
	if code, _ := do(t, admin, "POST", h.URL+"/api/v1/admin/enrollment-codes", "", map[string]string{"group": "servers"}); code != 200 {
		t.Errorf("admin making a code: %d", code)
	}
	// The same cookie from another site's page is refused.
	jar := admin.Jar
	foreign := &http.Client{Jar: jar}
	if code, _ := do(t, foreign, "POST", h.URL+"/api/v1/admin/enrollment-codes", "https://evil.example", map[string]string{"group": "servers"}); code != http.StatusForbidden {
		t.Errorf("cross-origin post: %d", code)
	}
	if code, _ := do(t, foreign, "POST", h.URL+"/api/v1/admin/enrollment-codes", "", map[string]string{"group": "servers"}); code != http.StatusForbidden {
		t.Errorf("post without Origin: %d", code)
	}
}

var mailLink = regexp.MustCompile(`/auth/link\?token=(\S+)`)

func TestEmailLinkSignInOverHTTP(t *testing.T) {
	h, _ := newHarness(t)
	admin := h.SignIn(t, "a@example.com", auth.Admin)
	if code, body := do(t, admin, "POST", h.URL+"/api/v1/admin/invites", "", map[string]string{"email": "new@example.com", "role": "viewer"}); code != 200 {
		t.Fatalf("invite: %d %s", code, body)
	}
	msgs := h.SMTP.Messages()
	if len(msgs) != 1 || msgs[0].To != "new@example.com" {
		t.Fatalf("mail = %+v", msgs)
	}
	token := mailLink.FindStringSubmatch(msgs[0].Data)[1]

	b := browser()
	// Fetching the link, as a mail scanner would, does not use it.
	do(t, browser(), "GET", h.URL+"/auth/link?token="+token, "", nil)
	code, _ := do(t, b, "POST", h.URL+"/auth/link", h.URL, "token="+url.QueryEscape(token))
	if code != http.StatusSeeOther {
		t.Fatalf("using the link: %d", code)
	}
	if code, me := do(t, b, "GET", h.URL+"/api/v1/me", "", nil); code != 200 || !strings.Contains(me, `"role":"viewer"`) {
		t.Fatalf("me after link: %d %s", code, me)
	}
	if code, _ := do(t, browser(), "POST", h.URL+"/auth/link", h.URL, "token="+url.QueryEscape(token)); code != http.StatusUnauthorized {
		t.Errorf("link used twice: %d", code)
	}

	// A sign-in link for a known person, and silence for an unknown one, with the same answer.
	_, known := do(t, browser(), "POST", h.URL+"/api/v1/auth/email", h.URL, map[string]string{"email": "new@example.com"})
	_, unknown := do(t, browser(), "POST", h.URL+"/api/v1/auth/email", h.URL, map[string]string{"email": "ghost@example.com"})
	if known != unknown || len(h.SMTP.Messages()) != 2 {
		t.Errorf("answers %q and %q, %d messages", known, unknown, len(h.SMTP.Messages()))
	}
	if code, _ := do(t, b, "POST", h.URL+"/api/v1/auth/signout", h.URL, nil); code != 200 {
		t.Errorf("sign out: %d", code)
	}
	if code, _ := do(t, b, "GET", h.URL+"/api/v1/me", "", nil); code != http.StatusUnauthorized {
		t.Errorf("me after sign out: %d", code)
	}
}

func TestSignInIsRateLimited(t *testing.T) {
	h, _ := newHarness(t)
	codes := map[int]int{}
	for range 25 {
		code, _ := do(t, browser(), "POST", h.URL+"/api/v1/auth/email", h.URL, map[string]string{"email": "x@example.com"})
		codes[code]++
	}
	if codes[200] != 20 || codes[http.StatusTooManyRequests] != 5 {
		t.Errorf("answers = %v, want 20 ok and 5 refused", codes)
	}
	// Enrollment has its own allowance: 30 hosts behind one address still enroll after the sign-ins
	// above used theirs up.
	key, _, _ := h.Auth.CreateGroupKey("test", "checks", time.Hour)
	for i := range 30 {
		if _, err := push.Enroll(context.Background(), h.URL, "", key, fmt.Sprintf("check-%d", i)); err != nil {
			t.Fatalf("enrollment %d: %v", i, err)
		}
	}
}

func TestEnrollAndMintOverHTTP(t *testing.T) {
	h, _ := newHarness(t)
	code, _ := h.Auth.CreateEnrollmentCode("test", "servers")
	token, err := push.Enroll(context.Background(), h.URL, code, "", "db-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := push.Enroll(context.Background(), h.URL, code, "", "db-2"); err == nil {
		t.Error("enrollment code used twice")
	}
	c := push.NewClient(h.URL)
	c.Token = token
	if _, err := c.Push(context.Background(), "db-1", "s", [][]byte{encodedBatch(t, 1, 1)}); err != nil {
		t.Errorf("enrolled push: %v", err)
	}
	minter, _, _ := h.Auth.CreateMinterToken("test", "scheduler")
	mint := func(bearer string, body ...string) (int, string) {
		b := `{"source":"task-1","ttl":"12h"}`
		if len(body) > 0 {
			b = body[0]
		}
		req, _ := http.NewRequest("POST", h.URL+"/api/v1/mint", strings.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+bearer)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(data)
	}
	if code, body := mint(minter); code != 200 || !strings.Contains(body, "wtt_") || !strings.Contains(body, `"expires_ms":`) {
		t.Errorf("mint: %d %s", code, body)
	}
	for _, b := range []string{`{"source":"task-1"}`, `{"source":"task-1","ttl":"169h"}`, `{"source":"task-1","ttl":"soon"}`} {
		if code, _ := mint(minter, b); code != http.StatusBadRequest {
			t.Errorf("mint %s: %d, want 400", b, code)
		}
	}
	if code, _ := mint(token); code != http.StatusForbidden {
		t.Errorf("mint with a source token: %d", code)
	}
	// db-1 is in servers: neither a minter nor another group's key may take it.
	if code, body := mint(minter, `{"source":"db-1","ttl":"1h"}`); code != http.StatusConflict {
		t.Errorf("mint db-1: %d %s", code, body)
	}
	key, _, _ := h.Auth.CreateGroupKey("test", "checks", time.Hour)
	res, err := http.Post(h.URL+"/api/v1/enroll", "application/json", strings.NewReader(`{"group_key":"`+key+`","source":"db-1"}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusConflict {
		t.Errorf("a checks key enrolled db-1: %d", res.StatusCode)
	}
	if _, err := c.Push(context.Background(), "db-1", "s", [][]byte{encodedBatch(t, 2, 1)}); err != nil {
		t.Errorf("db-1 after the refused claims: %v", err)
	}
}

// authenticator is a software passkey: an ES256 key that answers WebAuthn ceremonies the way a browser and
// platform authenticator would, so passkey registration and sign-in can be tested without a browser.
type authenticator struct {
	key    *ecdsa.PrivateKey
	credID []byte
	handle []byte
	count  uint32
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (a *authenticator) authData(rpID string, attested bool) []byte {
	rp := sha256.Sum256([]byte(rpID))
	flags := byte(0x01 | 0x04) // user present, user verified
	if attested {
		flags |= 0x40
	}
	a.count++
	out := append(rp[:], flags)
	out = binary.BigEndian.AppendUint32(out, a.count)
	if attested {
		out = append(out, make([]byte, 16)...)
		out = binary.BigEndian.AppendUint16(out, uint16(len(a.credID)))
		out = append(out, a.credID...)
		x, y := a.key.X.FillBytes(make([]byte, 32)), a.key.Y.FillBytes(make([]byte, 32))
		cose, _ := cbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: x, -3: y})
		out = append(out, cose...)
	}
	return out
}

func clientData(typ, challenge, origin string) []byte {
	data, _ := json.Marshal(map[string]any{"type": typ, "challenge": challenge, "origin": origin, "crossOrigin": false})
	return data
}

func (a *authenticator) register(t *testing.T, options, origin string) string {
	t.Helper()
	var o struct {
		PublicKey struct {
			Challenge string              `json:"challenge"`
			RP        struct{ ID string } `json:"rp"`
			User      struct{ ID string } `json:"user"`
		} `json:"publicKey"`
	}
	if err := json.Unmarshal([]byte(options), &o); err != nil {
		t.Fatal(err)
	}
	a.handle, _ = base64.RawURLEncoding.DecodeString(o.PublicKey.User.ID)
	att, _ := cbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": a.authData(o.PublicKey.RP.ID, true)})
	body, _ := json.Marshal(map[string]any{
		"id": b64(a.credID), "rawId": b64(a.credID), "type": "public-key",
		"response": map[string]string{"clientDataJSON": b64(clientData("webauthn.create", o.PublicKey.Challenge, origin)), "attestationObject": b64(att)},
	})
	return string(body)
}

func (a *authenticator) login(t *testing.T, options, origin, rpID string) string {
	t.Helper()
	var o struct {
		PublicKey struct {
			Challenge string `json:"challenge"`
		} `json:"publicKey"`
	}
	if err := json.Unmarshal([]byte(options), &o); err != nil {
		t.Fatal(err)
	}
	ad := a.authData(rpID, false)
	cd := clientData("webauthn.get", o.PublicKey.Challenge, origin)
	digest := sha256.Sum256(append(append([]byte{}, ad...), func() []byte { h := sha256.Sum256(cd); return h[:] }()...))
	sig, err := ecdsa.SignASN1(rand.Reader, a.key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{
		"id": b64(a.credID), "rawId": b64(a.credID), "type": "public-key",
		"response": map[string]string{"clientDataJSON": b64(cd), "authenticatorData": b64(ad), "signature": b64(sig), "userHandle": b64(a.handle)},
	})
	return string(body)
}

func TestPasskeyRegistrationAndSignIn(t *testing.T) {
	h, _ := newHarness(t)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	a := &authenticator{key: key, credID: []byte("credential-0123456789")}
	signedIn := h.SignIn(t, "pk@example.com", auth.Viewer)
	// SignIn's client adds the Origin header; ceremony cookies land in its jar.
	code, options := do(t, signedIn, "POST", h.URL+"/api/v1/auth/passkey/register/begin", "", nil)
	if code != 200 {
		t.Fatalf("register begin: %d %s", code, options)
	}
	if code, body := do(t, signedIn, "POST", h.URL+"/api/v1/auth/passkey/register/finish", "", a.register(t, options, h.URL)); code != 200 {
		t.Fatalf("register finish: %d %s", code, body)
	}

	b := browser()
	code, options = do(t, b, "POST", h.URL+"/api/v1/auth/passkey/login/begin", h.URL, nil)
	if code != 200 {
		t.Fatalf("login begin: %d", code)
	}
	assertion := a.login(t, options, h.URL, "localhost")
	if code, body := do(t, b, "POST", h.URL+"/api/v1/auth/passkey/login/finish", h.URL, assertion); code != 200 {
		t.Fatalf("login finish: %d %s", code, body)
	}
	// A challenge answers once: the same assertion sent again is refused.
	if code, _ := do(t, b, "POST", h.URL+"/api/v1/auth/passkey/login/finish", h.URL, assertion); code == 200 {
		t.Errorf("replayed assertion accepted")
	}
	if code, me := do(t, b, "GET", h.URL+"/api/v1/me", "", nil); code != 200 || !strings.Contains(me, "pk@example.com") {
		t.Fatalf("me after passkey: %d %s", code, me)
	}

	// An assertion made for another origin is refused, and so is one answering a challenge that was not
	// this browser's.
	other := browser()
	_, options = do(t, other, "POST", h.URL+"/api/v1/auth/passkey/login/begin", h.URL, nil)
	if code, _ := do(t, other, "POST", h.URL+"/api/v1/auth/passkey/login/finish", h.URL, a.login(t, options, "https://evil.example", "localhost")); code != http.StatusUnauthorized {
		t.Errorf("assertion for another origin: %d", code)
	}
	_, stale := do(t, browser(), "POST", h.URL+"/api/v1/auth/passkey/login/begin", h.URL, nil)
	third := browser()
	do(t, third, "POST", h.URL+"/api/v1/auth/passkey/login/begin", h.URL, nil)
	if code, _ := do(t, third, "POST", h.URL+"/api/v1/auth/passkey/login/finish", h.URL, a.login(t, stale, h.URL, "localhost")); code != http.StatusUnauthorized {
		t.Errorf("assertion for another browser's challenge: %d", code)
	}
}
