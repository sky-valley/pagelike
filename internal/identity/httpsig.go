package identity

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const SignatureTag = "pagelike-agent-auth"

// PublicKey is an RFC 7638 thumbprint and the exact public JWK it hashes.
type PublicKey struct {
	KeyID string          `json:"key_id"`
	JWK   json.RawMessage `json:"public_jwk"`
}

func Ed25519Key(pub ed25519.PublicKey) PublicKey {
	x := base64.RawURLEncoding.EncodeToString(pub)
	jwk := []byte(`{"crv":"Ed25519","kty":"OKP","x":"` + x + `"}`)
	sum := sha256.Sum256(jwk)
	return PublicKey{base64.RawURLEncoding.EncodeToString(sum[:]), jwk}
}

// Reject duplicate, private and unrecognized members before storing anything.
func ParsePublicKey(raw string) (PublicKey, error) {
	pub, err := decodePublicKey(raw)
	if err != nil {
		return PublicKey{}, err
	}
	return Ed25519Key(pub), nil
}

func decodePublicKey(raw string) (ed25519.PublicKey, error) {
	x, compact := strings.CutPrefix(raw, "ed25519:")
	if !compact {
		d := json.NewDecoder(strings.NewReader(raw))
		if t, err := d.Token(); err != nil || t != json.Delim('{') {
			return nil, ErrInvalidCredentials
		}
		fields := map[string]string{}
		for d.More() {
			t, err := d.Token()
			name, ok := t.(string)
			_, dup := fields[name]
			var v string
			if err != nil || !ok || dup || d.Decode(&v) != nil {
				return nil, ErrInvalidCredentials
			}
			fields[name] = v
		}
		if t, err := d.Token(); err != nil || t != json.Delim('}') || d.Decode(new(any)) != io.EOF ||
			len(fields) != 3 || fields["kty"] != "OKP" || fields["crv"] != "Ed25519" {
			return nil, ErrInvalidCredentials
		}
		x = fields["x"]
	}
	pub, err := base64.RawURLEncoding.Strict().DecodeString(x)
	if err != nil || len(pub) != ed25519.PublicKeySize || len(x) != base64.RawURLEncoding.EncodedLen(ed25519.PublicKeySize) {
		return nil, ErrInvalidCredentials
	}
	return ed25519.PublicKey(pub), nil
}

var (
	labelRE   = regexp.MustCompile(`^[a-z*][a-z0-9_.*-]*$`)
	fieldRE   = regexp.MustCompile("^[a-z0-9!#$%&'*+.^_`|~-]+$")
	nonceRE   = regexp.MustCompile(`^[A-Za-z0-9._~-]{16,128}$`)
	secondsRE = regexp.MustCompile(`^-?[0-9]{1,15}$`)
)

// RequestSignature is parsed before reading a potentially large request.
// Only VerifyKey followed by VerifyBody can produce a usable proof.
type RequestSignature struct {
	keyID, nonce, digest string
	created, expires     int64
	base, signature      []byte
	verified             *SignatureProof
}

type SignatureProof struct {
	keyID, jwk, nonce, credentialID string
	created, expires                int64
}

func (s *RequestSignature) validAt(now time.Time) bool {
	return s.expires > s.created && s.expires-s.created <= 60 && s.created <= now.Unix()+15 && s.expires >= now.Unix()-15
}

// R-PERM-L2 accepts one structured dictionary member. All permitted
// string values are tokens without escapes, commas or semicolons.
func ParseSignature(r *http.Request, trustProxy bool, now time.Time) (*RequestSignature, error) {
	h := r.Header
	if len(h.Values("Signature-Input")) != 1 || len(h.Values("Signature")) != 1 ||
		h.Values("Signature-Agent") != nil || h.Values("Authorization") != nil {
		return nil, ErrInvalidCredentials
	}
	label, input, ok := strings.Cut(h.Get("Signature-Input"), "=")
	encoded, match := strings.CutPrefix(h.Get("Signature"), label+"=:")
	if !ok || !labelRE.MatchString(label) || !match || len(encoded) != base64.StdEncoding.EncodedLen(ed25519.SignatureSize)+1 || !strings.HasSuffix(encoded, ":") {
		return nil, ErrInvalidCredentials
	}
	sig, err := base64.StdEncoding.Strict().DecodeString(encoded[:len(encoded)-1])
	if err != nil || len(sig) != ed25519.SignatureSize {
		return nil, ErrInvalidCredentials
	}
	list, params, ok := strings.Cut(input, ");")
	if !ok || !strings.HasPrefix(list, "(") {
		return nil, ErrInvalidCredentials
	}
	components := strings.Split(list[1:], " ")
	for i, v := range components {
		if len(v) < 3 || v[0] != '"' || v[len(v)-1] != '"' {
			return nil, ErrInvalidCredentials
		}
		components[i] = v[1 : len(v)-1]
	}
	p := map[string]string{}
	for param := range strings.SplitSeq(params, ";") {
		k, v, ok := strings.Cut(param, "=")
		if !ok || p[k] != "" || v == "" {
			return nil, ErrInvalidCredentials
		}
		switch k {
		case "created", "expires":
			if !secondsRE.MatchString(v) {
				return nil, ErrInvalidCredentials
			}
		case "keyid", "alg", "nonce", "tag":
			if len(v) < 3 || v[0] != '"' || v[len(v)-1] != '"' {
				return nil, ErrInvalidCredentials
			}
			v = v[1 : len(v)-1]
		default:
			return nil, ErrInvalidCredentials
		}
		p[k] = v
	}
	kid, err := base64.RawURLEncoding.Strict().DecodeString(p["keyid"])
	if len(p) != 6 || err != nil || len(kid) != sha256.Size || len(p["keyid"]) != base64.RawURLEncoding.EncodedLen(sha256.Size) || p["alg"] != "ed25519" || p["tag"] != SignatureTag || !nonceRE.MatchString(p["nonce"]) {
		return nil, ErrInvalidCredentials
	}
	s := &RequestSignature{signature: sig, keyID: p["keyid"], nonce: p["nonce"]}
	s.created, _ = strconv.ParseInt(p["created"], 10, 64)
	s.expires, _ = strconv.ParseInt(p["expires"], 10, 64)
	if !s.validAt(now) {
		return nil, ErrInvalidCredentials
	}
	scheme := "http"
	if IsTLS(r, trustProxy) {
		scheme = "https"
	}
	s.base, err = signatureBase(r, scheme, components, input)
	if err != nil {
		return nil, err
	}
	s.digest = strings.Trim(h.Get("Content-Digest"), " \t")
	return s, nil
}

func signatureBase(r *http.Request, scheme string, components []string, input string) ([]byte, error) {
	authority := strings.ToLower(r.Host)
	if scheme == "https" {
		authority = strings.TrimSuffix(authority, ":443")
	} else {
		authority = strings.TrimSuffix(authority, ":80")
	}
	if authority == "" || r.Method == "" {
		return nil, ErrInvalidCredentials
	}
	path := r.URL.EscapedPath()
	if path == "" {
		path = "/"
	}
	var b strings.Builder
	seen := map[string]bool{}
	for _, name := range components {
		if seen[name] {
			return nil, ErrInvalidCredentials
		}
		seen[name] = true
		var value string
		switch name {
		case "@method":
			value = strings.ToUpper(r.Method)
		case "@authority":
			value = authority
		case "@path":
			value = path
		case "@query":
			value = "?" + r.URL.RawQuery
		case "@target-uri":
			value = scheme + "://" + authority + path
			if r.URL.RawQuery != "" {
				value += "?" + r.URL.RawQuery
			}
		default:
			if !fieldRE.MatchString(name) || name == "signature" || name == "signature-input" {
				return nil, ErrInvalidCredentials
			}
			values := r.Header.Values(name)
			if len(values) == 0 {
				return nil, ErrInvalidCredentials
			}
			parts := make([]string, len(values))
			for i, v := range values {
				parts[i] = strings.Trim(v, " \t")
			}
			value = strings.Join(parts, ", ")
		}
		if strings.ContainsAny(value, "\r\n") {
			return nil, ErrInvalidCredentials
		}
		fmt.Fprintf(&b, "\"%s\": %s\n", name, value)
	}
	if !seen["@method"] || !(seen["@target-uri"] || seen["@authority"] && seen["@path"] && seen["@query"]) {
		return nil, ErrInvalidCredentials
	}
	if r.ContentLength > 0 || len(r.TransferEncoding) > 0 || r.Header.Values("Content-Digest") != nil {
		v := strings.Trim(r.Header.Get("Content-Digest"), " \t")
		encoded, ok := strings.CutPrefix(v, "sha-256=:")
		if !seen["content-digest"] || len(r.Header.Values("Content-Digest")) != 1 || !ok ||
			len(encoded) != base64.StdEncoding.EncodedLen(sha256.Size)+1 || !strings.HasSuffix(encoded, ":") {
			return nil, ErrInvalidCredentials
		}
		sum, err := base64.StdEncoding.Strict().DecodeString(encoded[:len(encoded)-1])
		if err != nil || len(sum) != sha256.Size {
			return nil, ErrInvalidCredentials
		}
	}
	b.WriteString(`"@signature-params": `)
	b.WriteString(input)
	return []byte(b.String()), nil
}

func contentDigest(sum []byte) string {
	return "sha-256=:" + base64.StdEncoding.EncodeToString(sum) + ":"
}

// SignRequest covers the URL as sent by the client. Incoming schemes instead
// come from the transport or a trusted proxy, never an absolute-form URL.
func SignRequest(r *http.Request, priv ed25519.PrivateKey, body []byte, now time.Time, extraHeaders ...string) error {
	if len(priv) != ed25519.PrivateKeySize || (r.URL.Scheme != "http" && r.URL.Scheme != "https") || r.Header.Values("Authorization") != nil || r.Header.Values("Signature-Agent") != nil {
		return ErrInvalidCredentials
	}
	key := Ed25519Key(priv.Public().(ed25519.PublicKey))
	components := []string{"@method", "@target-uri"}
	if len(body) > 0 || len(r.TransferEncoding) > 0 || r.Header.Values("Content-Digest") != nil {
		sum := sha256.Sum256(body)
		r.Header.Set("Content-Digest", contentDigest(sum[:]))
		components = append(components, "content-digest")
	}
	for name := range r.Header {
		if !fieldRE.MatchString(strings.ToLower(name)) {
			return ErrInvalidCredentials
		}
	}
	for _, h := range extraHeaders {
		name := strings.ToLower(h)
		if !fieldRE.MatchString(name) {
			return ErrInvalidCredentials
		}
		components = append(components, name)
	}
	input := fmt.Sprintf(`("%s");created=%d;expires=%d;keyid="%s";alg="ed25519";nonce="%s";tag="%s"`, strings.Join(components, `" "`), now.Unix(), now.Unix()+60, key.KeyID, agentToken(""), SignatureTag)
	base, err := signatureBase(r, r.URL.Scheme, components, input)
	if err != nil {
		return err
	}
	r.Header.Set("Signature-Input", "sig1="+input)
	r.Header.Set("Signature", "sig1=:"+base64.StdEncoding.EncodeToString(ed25519.Sign(priv, base))+":")
	return nil
}

func (s *RequestSignature) VerifyKey(raw string) error {
	s.verified = nil
	pub, err := decodePublicKey(raw)
	if err != nil {
		return err
	}
	key := Ed25519Key(pub)
	if key.KeyID != s.keyID || !ed25519.Verify(pub, s.base, s.signature) {
		return ErrInvalidCredentials
	}
	s.verified = &SignatureProof{keyID: key.KeyID, jwk: string(key.JWK), nonce: s.nonce, created: s.created, expires: s.expires}
	return nil
}

// VerifyPinned rejects unknown and inactive keys before reading any body.
func (u *Users) VerifyPinned(ctx context.Context, s *RequestSignature, knockID string) error {
	s.verified = nil
	if ok, err := u.agentTables(ctx, false); err != nil {
		return err
	} else if !ok {
		return ErrInvalidCredentials
	}
	var jwk, id string
	var err error
	if knockID != "" {
		err = u.DB.QueryRowContext(ctx, `SELECT public_jwk FROM agent_knocks WHERE id=? AND auth_kind='http-sig' AND key_id=?`, knockID, s.keyID).Scan(&jwk)
	} else {
		err = u.DB.QueryRowContext(ctx, `SELECT public_jwk,id FROM agent_credentials WHERE auth_kind='http-sig' AND key_id=? AND status='active' AND (expires_ms=0 OR expires_ms>?)`, s.keyID, time.Now().UnixMilli()).Scan(&jwk, &id)
	}
	if err != nil || s.VerifyKey(jwk) != nil {
		return ErrInvalidCredentials
	}
	s.verified.credentialID = id
	return nil
}

// MatchesBody also lets a first knock reject corrupt bytes before JSON decoding.
// A digest alone is never sufficient to authenticate a request.
func (s *RequestSignature) MatchesBody(sum []byte, n int64) bool {
	return n == 0 && s.digest == "" || len(sum) == sha256.Size && contentDigest(sum) == s.digest
}

func (s *RequestSignature) VerifyBody(sum []byte, n int64) (*SignatureProof, error) {
	if s.verified == nil || !s.MatchesBody(sum, n) {
		return nil, ErrInvalidCredentials
	}
	return s.verified, nil
}

// Keep the nonce through the last inclusive Unix second of clock skew.
// Recheck the window under the writer lock after potentially slow uploads.
func (p *SignatureProof) record(ctx context.Context, tx *sql.Tx, now time.Time) error {
	if p.keyID == "" || p.created > now.Unix()+15 || p.expires < now.Unix()-15 {
		return ErrInvalidCredentials
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM agent_nonces WHERE key_id=? AND expires_ms<?", p.keyID, now.Unix()*1000); err != nil {
		return err
	}
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM agent_nonces WHERE key_id=?", p.keyID).Scan(&count); err != nil {
		return err
	}
	if count >= 1024 {
		return ErrQuota
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO agent_nonces(key_id,nonce,expires_ms) VALUES (?,?,?) ON CONFLICT(key_id,nonce) DO NOTHING`, p.keyID, p.nonce, (p.expires+15)*1000)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrInvalidCredentials
	}
	return nil
}

func (u *Users) ResolveSignature(ctx context.Context, p *SignatureProof) (*Principal, error) {
	if p == nil || p.credentialID == "" {
		return nil, ErrInvalidCredentials
	}
	var c *Credential
	err := u.agentWrite(ctx, func(tx *sql.Tx, now time.Time) error {
		var err error
		c, err = activeIssuer(ctx, tx, p.credentialID, now)
		if err != nil || c.AuthKind != "http-sig" || c.KeyID != p.keyID || c.PublicJWK != p.jwk {
			return ErrInvalidCredentials
		}
		if err := p.record(ctx, tx, now); err != nil {
			return err
		}
		touchCredential(ctx, tx, c, now.UnixMilli())
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrInvalidCredentials
	}
	if err != nil {
		return nil, err
	}
	return agentPrincipal(c), nil
}
