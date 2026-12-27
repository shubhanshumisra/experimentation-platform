package auth

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testIssuer(t *testing.T) (*Issuer, *Verifier) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	iss := &Issuer{Key: priv, Clients: Clients{
		"panel-viewer": {SecretSHA256: HashSecret("s-viewer"), Role: "viewer"},
		"panel-editor": {SecretSHA256: HashSecret("s-editor"), Role: "editor"},
	}}
	return iss, &Verifier{Key: pub}
}

func tokenRequest(t *testing.T, iss *Issuer, form url.Values, id, secret string) (int, map[string]any) {
	t.Helper()
	r := httptest.NewRequest("POST", "/oauth/token", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if id != "" {
		r.SetBasicAuth(id, secret)
	}
	w := httptest.NewRecorder()
	iss.ServeHTTP(w, r)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func TestClientCredentialsGrant(t *testing.T) {
	iss, ver := testIssuer(t)
	cc := url.Values{"grant_type": {"client_credentials"}}

	code, out := tokenRequest(t, iss, cc, "panel-editor", "s-editor")
	if code != 200 || out["token_type"] != "Bearer" || out["scope"] != "experiments.read experiments.write experiments.start" {
		t.Fatalf("%d %v", code, out)
	}
	p, err := ver.Verify(out["access_token"].(string))
	if err != nil || p.Client != "panel-editor" || !p.Has(ScopeStart) || p.Has(ScopeKill) {
		t.Fatalf("%+v %v", p, err)
	}

	// A narrower token: only the scopes asked for.
	narrow := url.Values{"grant_type": {"client_credentials"}, "scope": {"experiments.read"}}
	_, out = tokenRequest(t, iss, narrow, "panel-editor", "s-editor")
	if p, _ := ver.Verify(out["access_token"].(string)); !p.Has(ScopeRead) || p.Has(ScopeWrite) {
		t.Fatalf("narrow token has %v", p.Scopes)
	}

	// Client ID and secret in the form body work too.
	body := url.Values{"grant_type": {"client_credentials"}, "client_id": {"panel-viewer"}, "client_secret": {"s-viewer"}}
	if code, out := tokenRequest(t, iss, body, "", ""); code != 200 || out["scope"] != "experiments.read" {
		t.Fatalf("form credentials: %d %v", code, out)
	}
}

func TestTokenEndpointErrors(t *testing.T) {
	iss, _ := testIssuer(t)
	cc := url.Values{"grant_type": {"client_credentials"}}
	for _, c := range []struct {
		name, id, secret string
		form             url.Values
		code             int
		err              string
	}{
		{"wrong secret", "panel-editor", "nope", cc, 401, "invalid_client"},
		{"unknown client", "ghost", "s-editor", cc, 401, "invalid_client"},
		{"no credentials", "", "", cc, 401, "invalid_client"},
		{"password grant", "panel-editor", "s-editor", url.Values{"grant_type": {"password"}}, 400, "unsupported_grant_type"},
		{"scope above role", "panel-viewer", "s-viewer", url.Values{"grant_type": {"client_credentials"}, "scope": {"experiments.read experiments.kill"}}, 400, "invalid_scope"},
	} {
		code, out := tokenRequest(t, iss, c.form, c.id, c.secret)
		if code != c.code || out["error"] != c.err {
			t.Errorf("%s: got %d %v, want %d %s", c.name, code, out, c.code, c.err)
		}
	}
}

func TestVerifierRejects(t *testing.T) {
	iss, ver := testIssuer(t)
	now := time.Unix(1_800_000_000, 0)
	iss.Now = func() time.Time { return now }
	tok, _, err := iss.Mint("panel-editor", Roles["editor"])
	if err != nil {
		t.Fatal(err)
	}

	ver.Now = func() time.Time { return now.Add(time.Minute) }
	if _, err := ver.Verify(tok); err != nil {
		t.Fatalf("fresh token rejected: %v", err)
	}
	ver.Now = func() time.Time { return now.Add(DefaultTokenTTL + time.Second) }
	if _, err := ver.Verify(tok); !errors.Is(err, ErrTokenExpired) {
		t.Fatalf("expired token: %v", err)
	}
	ver.Now = func() time.Time { return now }

	// Another key's signature.
	_, other, _ := ed25519.GenerateKey(nil)
	forged, _, _ := (&Issuer{Key: other, Now: iss.Now}).Mint("panel-editor", Roles["lifecycle_admin"])
	if _, err := ver.Verify(forged); !errors.Is(err, ErrTokenSignature) {
		t.Fatalf("forged token: %v", err)
	}
	// Scopes edited after signing.
	parts := strings.Split(tok, ".")
	parts[1] = "eyK" + parts[1][3:]
	if _, err := ver.Verify(strings.Join(parts, ".")); err == nil {
		t.Fatal("tampered payload accepted")
	}
	// alg "none" and garbage.
	for _, bad := range []string{"eyJhbGciOiJub25lIn0." + parts[1] + ".", "x.y.z", "not-a-jwt"} {
		if _, err := ver.Verify(bad); !errors.Is(err, ErrUnauthenticated) {
			t.Fatalf("%q accepted", bad)
		}
	}
	// A token for another audience.
	wrongAud, _, _ := (&Issuer{Key: iss.Key, Now: iss.Now, Audience: "billing"}).Mint("panel-editor", nil)
	if _, err := ver.Verify(wrongAud); !errors.Is(err, ErrTokenAudience) {
		t.Fatalf("wrong audience: %v", err)
	}

	r := httptest.NewRequest("GET", "/", nil)
	if _, err := ver.Authenticate(r); !errors.Is(err, ErrUnauthenticated) {
		t.Fatal("request without a token accepted")
	}
	r.Header.Set("Authorization", "Bearer "+tok)
	if p, err := ver.Authenticate(r); err != nil || p.Client != "panel-editor" {
		t.Fatalf("%+v %v", p, err)
	}
}

func TestLoadClientsAndKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "clients.json")
	os.WriteFile(path, []byte(`{"panel":{"secretSha256":"`+HashSecret("x")+`","role":"editor"}}`), 0o600)
	c, err := LoadClients(path)
	if err != nil || c["panel"].Role != "editor" || !c["panel"].check("x") || c["panel"].check("y") {
		t.Fatalf("%v %v", c, err)
	}
	os.WriteFile(path, []byte(`{"panel":{"secretSha256":"`+HashSecret("x")+`","role":"superuser"}}`), 0o600)
	if _, err := LoadClients(path); err == nil {
		t.Fatal("unknown role accepted")
	}
	os.WriteFile(path, []byte(`{"panel":{"secretSha256":"plain-secret","role":"editor"}}`), 0o600)
	if _, err := LoadClients(path); err == nil {
		t.Fatal("unhashed secret accepted")
	}

	_, priv, _ := ed25519.GenerateKey(nil)
	pemBytes, err := EncodeSigningKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	kp := filepath.Join(dir, "key.pem")
	os.WriteFile(kp, pemBytes, 0o600)
	got, err := LoadSigningKey(kp)
	if err != nil || !got.Equal(priv) {
		t.Fatalf("key round trip: %v", err)
	}
}
