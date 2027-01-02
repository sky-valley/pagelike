package identity

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func signingKey(t *testing.T) (PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return Ed25519Key(pub), priv
}

func TestSignatureBaseAbsoluteTargetURI(t *testing.T) {
	for _, tc := range []struct{ url, want string }{
		{"http://other.example/a%2Fb?a=%2B&b=1", "https://example.org/a%2Fb?a=%2B&b=1"},
		{"http://other.example?", "https://example.org/"},
		{"http://other.example?x=1", "https://example.org/?x=1"},
	} {
		r, err := http.NewRequest("GET", tc.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Host = "EXAMPLE.org:443"
		base, err := signatureBase(r, "https", []string{"@method", "@target-uri"}, "params")
		if err != nil || !strings.Contains(string(base), `"@target-uri": `+tc.want+"\n") {
			t.Errorf("absolute target %s: %q, %v", tc.url, base, err)
		}
	}
}

func TestPublicJWK(t *testing.T) {
	key, priv := signingKey(t)
	x := base64.RawURLEncoding.EncodeToString(priv.Public().(ed25519.PublicKey))
	raw := `{ "kty":"OKP", "x":"` + x + `", "crv":"Ed25519" }`
	canonical := `{"crv":"Ed25519","kty":"OKP","x":"` + x + `"}`
	sum := sha256.Sum256([]byte(canonical))
	for _, s := range []string{raw, canonical, "ed25519:" + x} {
		got, err := ParsePublicKey(s)
		if err != nil || string(got.JWK) != canonical || got.KeyID != base64.RawURLEncoding.EncodeToString(sum[:]) || got.KeyID != key.KeyID {
			t.Fatalf("public key mismatch: %v", err)
		}
	}
	for _, s := range []string{
		strings.Replace(raw, "{", `{"d":"bad",`, 1), strings.Replace(raw, "{", `{"x":"duplicate",`, 1),
		strings.Replace(raw, "{", `{"kid":"extra",`, 1), strings.Replace(raw, "Ed25519", "X25519", 1),
		strings.Replace(raw, "OKP", "RSA", 1), strings.Replace(raw, x, x+"=", 1),
		strings.Replace(raw, x, x[:40], 1), "ed25519:" + x + "=", "ed25519:" + x[:42] + "!", raw + raw,
	} {
		if _, err := ParsePublicKey(s); err == nil {
			t.Error("invalid JWK accepted")
		}
	}
}

func TestSignatureComponents(t *testing.T) {
	key, priv := signingKey(t)
	now := time.Unix(1000, 0)
	// Build this base independently, including reordered parameters and the
	// literal question mark for an absent query (RFC 9421 section 2.2.7).
	for _, query := range []string{"", "?", "?b=1&a=%2F&a=+"} {
		r, _ := http.NewRequest("get", "http://EXAMPLE.org:80/a%2Fb"+query, nil)
		r.Header.Add("X-Test", " one \t")
		r.Header.Add("X-Test", "two  ")
		input := `("@method" "@authority" "@path" "@query" "x-test");tag="pagelike-agent-auth";nonce="abcdefghijklmnop";alg="ed25519";expires=1060;created=1000;keyid="` + key.KeyID + `"`
		base := `"@method": GET
"@authority": example.org
"@path": /a%2Fb
"@query": ?` + strings.TrimPrefix(query, "?") + `
"x-test": one, two
"@signature-params": ` + input
		r.Header.Set("Signature-Input", "test="+input)
		r.Header.Set("Signature", "test=:"+base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(base)))+":")
		s, err := ParseSignature(r, false, now)
		if err != nil || s.VerifyKey(string(key.JWK)) != nil {
			t.Fatalf("component base rejected for %q", query)
		}
		if _, err := s.VerifyBody(nil, 0); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSignatureValidation(t *testing.T) {
	key, priv := signingKey(t)
	other, _ := signingKey(t)
	now := time.Unix(1000, 0)
	body := "raw\x00body"
	sum := sha256.Sum256([]byte(body))
	r, _ := http.NewRequest("PUT", "https://EXAMPLE.org:443/doc?q=1", strings.NewReader(body))
	r.Header.Add("Range", "selector=#id")
	if err := SignRequest(r, priv, []byte(body), now, "Range"); err != nil {
		t.Fatal(err)
	}
	r.Header.Set("X-Forwarded-Proto", "https")
	s, err := ParseSignature(r, true, now)
	if err != nil || !strings.Contains(string(s.base), `"@target-uri": https://example.org/doc?q=1`) || s.VerifyKey(string(key.JWK)) != nil {
		t.Fatal("signed target rejected", err)
	}
	if _, err := s.VerifyBody(sum[:], int64(len(body))); err != nil {
		t.Fatal(err)
	}
	if _, err := s.VerifyBody([]byte("wrong"), 5); err == nil {
		t.Fatal("wrong body accepted")
	}
	if s.VerifyKey(string(other.JWK)) == nil {
		t.Fatal("wrong key accepted")
	}
	for _, delta := range []int{-16, -15, 75, 76} {
		_, err := ParseSignature(r, true, now.Add(time.Duration(delta)*time.Second))
		if (err == nil) != (delta >= -15 && delta <= 75) {
			t.Errorf("skew %d: %v", delta, err)
		}
	}
	input := r.Header.Get("Signature-Input")
	nonce := `;nonce="` + s.nonce + `"`
	for _, pair := range [][2]string{
		{"sig1=", "bad="}, {"sig1=", "sig1=(),sig1="}, {"ed25519", "none"}, {"ed25519", "hs256"}, {SignatureTag, "web-bot-auth"},
		{"created=1000", "created=1000.0"}, {"expires=1060", "expires=1061"}, {"expires=1060", "expires=1000"},
		{nonce, ""}, {nonce, `;nonce="short"`}, {nonce, nonce + nonce}, {nonce, `;nonce="abcdefghijklmnop/"`},
		{";tag=", `;unknown=1;tag=`}, {`"@method"`, `"@method" "@method"`}, {`"@method"`, `"@method";sf`},
		{`"@method" `, ""}, {`"@target-uri"`, `"@path" "@query"`}, {` "content-digest"`, ""},
	} {
		bad := r.Clone(t.Context())
		bad.Header.Set("Signature-Input", strings.Replace(input, pair[0], pair[1], 1))
		if _, err := ParseSignature(bad, true, now); err == nil {
			t.Errorf("accepted substitution %q", pair)
		}
	}
	for name, mutate := range map[string]func(*http.Request){
		"method":    func(q *http.Request) { q.Method = "GET" },
		"host":      func(q *http.Request) { q.Host = "other.example" },
		"path":      func(q *http.Request) { q.URL.Path = "/new" },
		"query":     func(q *http.Request) { q.URL.RawQuery = "q=2" },
		"scheme":    func(q *http.Request) { q.Header.Del("X-Forwarded-Proto") },
		"header":    func(q *http.Request) { q.Header.Add("Range", "another") },
		"newline":   func(q *http.Request) { q.Header.Add("Range", "\r\n") },
		"no digest": func(q *http.Request) { q.Header.Del("Content-Digest") },
		"digest padding": func(q *http.Request) {
			q.Header.Set("Content-Digest", strings.Replace(q.Header.Get("Content-Digest"), "=:", ":", 1))
		},
		"duplicate input":     func(q *http.Request) { q.Header.Add("Signature-Input", input) },
		"duplicate signature": func(q *http.Request) { q.Header.Add("Signature", q.Header.Get("Signature")) },
		"bad byte sequence":   func(q *http.Request) { q.Header.Set("Signature", strings.TrimSuffix(q.Header.Get("Signature"), ":")) },
		"external":            func(q *http.Request) { q.Header.Set("Signature-Agent", "external") },
	} {
		q := r.Clone(t.Context())
		mutate(q)
		if sig, err := ParseSignature(q, true, now); err == nil && sig.VerifyKey(string(key.JWK)) == nil {
			t.Errorf("accepted changed %s", name)
		}
	}
}

func TestSignatureReplay(t *testing.T) {
	ctx, u := t.Context(), newUsers(t)
	key, priv := signingKey(t)
	if err := u.Upsert(ctx, User{Sub: "runner", Roles: []string{"admin"}}, ""); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	r, _ := http.NewRequest("GET", "http://example.org/", nil)
	if err := SignRequest(r, priv, nil, now); err != nil {
		t.Fatal(err)
	}
	sig, err := ParseSignature(r, false, now)
	if err != nil {
		t.Fatal(err)
	}
	if u.VerifyPinned(ctx, sig, "") == nil {
		t.Fatal("unapproved key")
	}
	// mintCredential is the inside of a first credential; the tables come with its callers.
	if _, err := u.agentTables(ctx, true); err != nil {
		t.Fatal(err)
	}
	opts := CredentialOptions{Sub: "runner", Roles: []string{"reader"}, Sponsor: "owner", DelegatedBy: "parent"}
	_, c, err := mintCredential(ctx, u.DB, opts, now, &SignatureProof{keyID: key.KeyID, jwk: string(key.JWK)})
	if err != nil {
		t.Fatal(err)
	}
	verify := func(s *RequestSignature) (*Principal, error) {
		if err := u.VerifyPinned(ctx, s, ""); err != nil {
			return nil, err
		}
		proof, err := s.VerifyBody(nil, 0)
		if err != nil {
			return nil, err
		}
		return u.ResolveSignature(ctx, proof)
	}
	sig.signature[0] ^= 1
	if _, err := verify(sig); err != ErrInvalidCredentials {
		t.Fatal("invalid signature", err)
	}
	sig.signature[0] ^= 1
	pr, err := verify(sig)
	if err != nil || pr.AuthKind != "http-sig" || pr.Session != "" || pr.Claims["auth_kind"] != "http-sig" || pr.CredentialID != c.ID || pr.Scope == nil || !slices.Equal(pr.Roles, opts.Roles) || pr.Sponsor != "owner" || pr.DelegatedBy != "parent" {
		t.Fatal("bad agent principal", err)
	}
	if _, err := verify(sig); err != ErrInvalidCredentials {
		t.Fatal("replay", err)
	}
	var expires int64
	if err := u.DB.QueryRow("SELECT expires_ms FROM agent_nonces WHERE key_id=?", key.KeyID).Scan(&expires); err != nil || expires != (sig.expires+15)*1000 {
		t.Fatal("wrong replay window", err)
	}
	if _, err := u.DB.Exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<1023)
 INSERT INTO agent_nonces SELECT ?,i,? FROM n`, key.KeyID, expires); err != nil {
		t.Fatal(err)
	}
	if err := SignRequest(r, priv, nil, now); err != nil {
		t.Fatal(err)
	}
	sig, err = ParseSignature(r, false, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verify(sig); err != ErrQuota {
		t.Fatal("nonce quota", err)
	}
	if _, err := u.DB.Exec("UPDATE agent_nonces SET expires_ms=1 WHERE nonce='1'"); err != nil {
		t.Fatal(err)
	}
	if _, err := verify(sig); err != nil {
		t.Fatal("expired nonce blocked a new one", err)
	}
	if err := u.RevokeCredential(ctx, c.ID, false); err != nil || u.VerifyPinned(ctx, sig, "") == nil {
		t.Fatal("revoked key", err)
	}
}
