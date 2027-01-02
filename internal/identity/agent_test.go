package identity

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func mint(t *testing.T, u *Users, o CredentialOptions) (string, *Credential) {
	t.Helper()
	token, c, err := u.CreateBearerCredential(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	return token, c
}

func TestBearerCredential(t *testing.T) {
	ctx := t.Context()
	u := newUsers(t)
	if _, _, err := u.CreateBearerCredential(ctx, CredentialOptions{Sub: " "}); err == nil {
		t.Fatal("empty subject accepted")
	}
	if err := u.Upsert(ctx, User{Sub: "worker", Roles: []string{"admin"}}, ""); err != nil {
		t.Fatal(err)
	}
	token, c := mint(t, u, CredentialOptions{Sub: "worker", Roles: []string{"reader"}, Resources: []string{"/{a,b}/*"}, Methods: []string{"GET"}, TTL: time.Hour, Sponsor: "owner", DelegatedBy: "parent"})
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(token, "agt_"))
	if err != nil || len(raw) != 32 || !strings.HasPrefix(token, "agt_") || !strings.HasPrefix(token, c.Prefix) || len(c.Prefix) >= len(token) {
		t.Fatal("bad bearer format or prefix")
	}
	var stored string
	if err := u.DB.QueryRow("SELECT secret_hash FROM agent_credentials WHERE id=? AND key_id IS NULL", c.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte(token))
	if stored != hex.EncodeToString(hash[:]) || u.HasPasswordAccounts(ctx) || !u.CredentialActive(ctx, c.ID) {
		t.Fatal("bad credential storage or identity state")
	}
	for _, bad := range []string{"", "pk_" + token[4:], token + "x", "agt_" + strings.Repeat("x", 43)} {
		if pr, err := u.ResolveBearer(ctx, bad); pr != nil || !errors.Is(err, ErrInvalidCredentials) {
			t.Fatal("accepted invalid credential")
		}
	}
	p, err := u.ResolveBearer(ctx, token)
	if err != nil || !p.Authenticated || p.Sub != "worker" || p.Username != p.Sub || p.Session != "" || !slices.Equal(p.Roles, []string{"reader"}) ||
		p.Scope == nil || !slices.Equal(p.Scope.Roles, p.Roles) || !slices.Equal(p.Scope.Resources, c.Resources) || !slices.Equal(p.Scope.Methods, c.Methods) {
		t.Fatalf("bad principal: %+v %v", p, err)
	}
	claims := AuthVars(p, p.Roles)["claims"].(map[string]any)
	section := AuthSection(p, p.Roles)
	for k, v := range map[string]string{"auth_kind": "bearer", "cred_id": c.ID, "sponsor": "owner", "delegated_by": "parent"} {
		if claims[k] != v || !strings.Contains(section, `itemprop="`+k+`" content="`+v+`"`) {
			t.Errorf("missing claim %s", k)
		}
	}
	if len(claims) != 4 || strings.Contains(section, token) || strings.Contains(section, stored) {
		t.Fatal("unexpected claims")
	}
	got, err := u.GetCredential(ctx, c.ID)
	if err != nil || got.LastUsedMS == 0 || got.ExpiresMS <= got.CreatedMS {
		t.Fatal("missing usage or expiry")
	}
	// A nonzero, recent timestamp must remain exactly as stored.
	for _, age := range []time.Duration{time.Minute, 6 * time.Minute} {
		last := time.Now().Add(-age).UnixMilli()
		if _, err := u.DB.Exec("UPDATE agent_credentials SET last_used_ms=? WHERE id=?", last, c.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := u.ResolveBearer(ctx, token); err != nil {
			t.Fatal(err)
		}
		rows, err := u.ListCredentials(ctx)
		if err != nil || len(rows) != 1 || (rows[0].LastUsedMS != last) != (age > 5*time.Minute) {
			t.Fatalf("last_used_ms debounce at %v: %v", age, err)
		}
	}
}

func TestAgentRevocation(t *testing.T) {
	ctx := t.Context()
	u := newUsers(t)
	if err := u.Upsert(ctx, User{Sub: "worker"}, ""); err != nil {
		t.Fatal(err)
	}
	rootToken, root := mint(t, u, CredentialOptions{Sub: "worker"})
	_, child := mint(t, u, CredentialOptions{Sub: "child", ParentCredID: root.ID})
	leafToken, leaf := mint(t, u, CredentialOptions{Sub: "leaf", ParentCredID: child.ID})
	_, other := mint(t, u, CredentialOptions{Sub: "other"})
	if err := u.RevokeCredential(ctx, child.ID, false); err != nil || u.CredentialActive(ctx, child.ID) || !u.CredentialActive(ctx, leaf.ID) {
		t.Fatalf("single revoke: %v", err)
	}
	if err := u.RevokeCredential(ctx, root.ID, true); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{rootToken, leafToken} {
		if _, err := u.ResolveBearer(ctx, token); err == nil {
			t.Fatal("revoked credential resolved")
		}
	}
	if u.CredentialActive(ctx, leaf.ID) || u.CredentialActive(ctx, "missing") || !u.CredentialActive(ctx, other.ID) {
		t.Fatal("wrong cascade set")
	}
	_, a := mint(t, u, CredentialOptions{Sub: "worker"})
	_, b := mint(t, u, CredentialOptions{Sub: "worker"})
	if err := u.Delete(ctx, "worker"); err != nil || u.CredentialActive(ctx, a.ID) || u.CredentialActive(ctx, b.ID) || !u.CredentialActive(ctx, other.ID) {
		t.Fatalf("delete user: %v", err)
	}
}

func TestPruneAgents(t *testing.T) {
	ctx := t.Context()
	u := newUsers(t)
	token, expired := mint(t, u, CredentialOptions{Sub: "expired"})
	_, revoked := mint(t, u, CredentialOptions{Sub: "revoked"})
	_, active := mint(t, u, CredentialOptions{Sub: "active"})
	if err := u.RevokeCredential(ctx, revoked.ID, false); err != nil {
		t.Fatal(err)
	}
	recent := time.Now().Add(-time.Minute).UnixMilli()
	if _, err := u.DB.Exec("UPDATE agent_credentials SET expires_ms=? WHERE id=?", recent, expired.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := u.ResolveBearer(ctx, token); err == nil || u.CredentialActive(ctx, expired.ID) {
		t.Fatal("expired credential active")
	}
	if err := u.PruneAgents(ctx); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"SELECT count(*)=3 FROM agent_credentials",
	} {
		var ok bool
		if err := u.DB.QueryRow(q).Scan(&ok); err != nil || !ok {
			t.Errorf("%s: %v", q, err)
		}
	}
	if _, err := u.DB.Exec("UPDATE agent_credentials SET expires_ms=1 WHERE expires_ms>0; UPDATE agent_credentials SET revoked_ms=1 WHERE status='revoked'"); err != nil {
		t.Fatal(err)
	}
	if err := u.PruneAgents(ctx); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*Credential{expired, revoked} {
		if _, err := u.GetCredential(ctx, c.ID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("old ended credential retained")
		}
	}
	if !u.CredentialActive(ctx, active.ID) {
		t.Fatal("pruned active credential")
	}
}
