package identity

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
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
	if child.Sub != "ag_"+child.ID || leaf.Sub != "ag_"+leaf.ID {
		t.Fatal("a direct mint accepted a caller-supplied child name")
	}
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
	if _, err := u.DB.Exec(`
		INSERT INTO agent_nonces VALUES ('key','expired',1),('key','fresh',9999999999999);
		INSERT INTO agent_knocks(id,continuation_hash,created_ms,expires_ms) VALUES ('pending','test',0,1);
		INSERT INTO agent_invites(id,secret_hash,created_ms,expires_ms,uses_remaining) VALUES
		 ('expired','a',0,1,1),('spent','b',0,9999999999999,0),('fresh','c',0,9999999999999,1);`); err != nil {
		t.Fatal(err)
	}
	if err := u.PruneAgents(ctx); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"SELECT count(*)=3 FROM agent_credentials",
		"SELECT count(*)=1 AND min(nonce)='fresh' FROM agent_nonces",
		"SELECT count(*)=1 AND min(id)='fresh' FROM agent_invites",
		"SELECT status='expired' AND continuation_hash IS NULL FROM agent_knocks",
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

func TestValidateSub(t *testing.T) {
	for _, sub := range []string{"", " ", "*", "users", "UsERs", "authenticated", "role:admin", "ROLE:a", "a b", "a/b", "a@b", "a\n", "-a", strings.Repeat("x", 65)} {
		if ValidateSub(sub) == nil {
			t.Errorf("accepted %q", sub)
		}
	}
	for _, sub := range []string{"A", "node-7.example.org", "agent_2", strings.Repeat("x", 64)} {
		if err := ValidateSub(sub); err != nil {
			t.Errorf("%q: %v", sub, err)
		}
	}
}

func TestKnockApprovalDigest(t *testing.T) {
	k := Knock{ID: "abc", AuthKind: "bearer", Grant: CredentialOptions{Sub: "worker"}}
	check := func(canonical string) {
		t.Helper()
		sum := sha256.Sum256([]byte(canonical))
		if got := k.ApprovalDigest(); got != "sha256:"+hex.EncodeToString(sum[:]) {
			t.Fatalf("unexpected approval digest %s", got)
		}
	}
	check(`{"knock_id":"abc","sub":"worker","auth_kind":"bearer","key_id":"","roles":[],"resources":[],"methods":[]}`)
	k.AuthKind, k.KeyID = "http-sig", "key"
	k.Grant.Roles = []string{"reader", "editor", "reader"}
	k.Grant.Resources = []string{"/z", "/a&b", "/z"}
	k.Grant.Methods = []string{"put", "Get", "GET"}
	const canonical = `{"knock_id":"abc","sub":"worker","auth_kind":"http-sig","key_id":"key","roles":["editor","reader"],"resources":["/a&b","/z"],"methods":["GET","PUT"]}`
	check(canonical)
	if !slices.Equal(k.Grant.Methods, []string{"put", "Get", "GET"}) || k.Grant.Roles[0] != "reader" || k.Grant.Resources[0] != "/z" {
		t.Fatal("digest mutated requested scope")
	}
	k.Message, k.Grant.Label = "new purpose", "new label"
	k.Grant.Roles = []string{"editor", "reader"}
	k.Grant.Resources = []string{"/a&b", "/z"}
	k.Grant.Methods = []string{"get", "PUT"}
	check(canonical)
}

func TestKnockSanitizationAndClaim(t *testing.T) {
	u, ctx := newUsers(t), t.Context()
	a := Admission{AllowBearerKnock: true, Mode: "open"}
	in := KnockRequest{Sub: "runner", Label: "<b>\x1b[31mred\x1b[0m\u202e\x00  \n\t" + strings.Repeat("界", 100), Message: "\u2066\x1b[2J\u009b31m" + strings.Repeat("é", 300)}
	out, err := u.CreateKnock(ctx, a, in)
	if err != nil {
		t.Fatal(err)
	}
	k := out.Knock
	if utf8.RuneCountInString(k.Grant.Label) != 64 || !strings.HasPrefix(k.Grant.Label, "bred 界") || k.Message != strings.Repeat("é", 240) {
		t.Fatal("unsafe label or purpose")
	}
	if !regexp.MustCompile(`^[A-HJ-NP-Z2-9]{4}-[A-HJ-NP-Z2-9]{4}$`).MatchString(out.UserCode) || !strings.HasPrefix(out.ContinuationToken, "kct_") {
		t.Fatal("invalid pairing")
	}
	var hash string
	if err := u.DB.QueryRow("SELECT continuation_hash FROM agent_knocks").Scan(&hash); err != nil || hash != tokenHash(out.ContinuationToken) {
		t.Fatal("unsafe continuation storage")
	}
	by := Approver{Sub: "operator"}
	digest := k.ApprovalDigest()
	for _, bad := range []string{"", "sha256:" + strings.Repeat("0", 64)} {
		if _, err := u.ApproveKnock(ctx, k.ID, 1, out.UserCode, bad, by, a, CredentialOptions{}); !errors.Is(err, ErrDigest) {
			t.Fatalf("invalid digest: %v", err)
		}
	}
	if _, err := u.ApproveKnock(ctx, k.ID, 1, out.UserCode, digest, by, a, CredentialOptions{Sub: "*"}); !errors.Is(err, ErrInvalidSub) {
		t.Fatal("approved invalid subject")
	}
	if _, err := u.ApproveKnock(ctx, k.ID, 1, out.UserCode, digest, by, a, CredentialOptions{}); err != nil {
		t.Fatal(err)
	}
	if cs, err := u.ListCredentials(ctx); err != nil || len(cs) != 0 {
		t.Fatal("mint before claim")
	}
	tokens := make(chan string, 16)
	raceAgent(t, 16, 1, ErrGone, func() error {
		result, err := u.PollKnock(ctx, k.ID, out.ContinuationToken)
		if err == nil {
			tokens <- result.AccessToken
		}
		return err
	})
	token := <-tokens
	if !strings.HasPrefix(token, "agt_") {
		t.Fatal("missing access token")
	}
	var claimed bool
	if err := u.DB.QueryRow(`SELECT c.secret_hash,k.continuation_hash IS NULL AND k.claimed_ms IS NOT NULL FROM agent_knocks k JOIN agent_credentials c ON c.id=k.credential_id`).Scan(&hash, &claimed); err != nil || !claimed || hash != tokenHash(token) {
		t.Fatal("unsafe claim storage", err)
	}
	if _, err := u.PollKnock(ctx, k.ID, out.ContinuationToken); !errors.Is(err, ErrGone) {
		t.Fatal("duplicate claim")
	}
	if _, err := u.DB.Exec("UPDATE agent_knocks SET claimed_ms=1,decided_ms=1"); err != nil {
		t.Fatal(err)
	}
	if err := u.PruneAgents(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := u.GetKnock(ctx, k.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("old decision survived prune")
	}
}

func raceAgent(t *testing.T, n, want int, other error, fn func() error) {
	t.Helper()
	start, done := make(chan struct{}), make(chan error, n)
	for range n {
		go func() { <-start; done <- fn() }()
	}
	close(start)
	success := 0
	for range n {
		if err := <-done; err == nil {
			success++
		} else if !errors.Is(err, other) {
			t.Errorf("unexpected concurrent result %v", err)
		}
	}
	if success != want {
		t.Fatalf("%d successes, want %d", success, want)
	}
}

func TestKnockCapacityAndDecisionRace(t *testing.T) {
	u, ctx := newUsers(t), t.Context()
	a := Admission{AllowBearerKnock: true, Mode: "open", MaxPending: 4}
	create := func() (*AdmissionResult, error) { return u.CreateKnock(ctx, a, KnockRequest{Sub: "worker"}) }
	first, err := create()
	if err != nil {
		t.Fatal(err)
	}
	raceAgent(t, 22, 3, ErrTooManyPending, func() error { _, err := create(); return err })
	if k, err := u.GetKnock(ctx, first.Knock.ID); err != nil || k.Status != "pending" {
		t.Fatal("evicted existing knock")
	}
	if _, err := u.DB.Exec("UPDATE agent_knocks SET expires_ms=1 WHERE id=?", first.Knock.ID); err != nil {
		t.Fatal(err)
	}
	next, err := create()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.PollKnock(ctx, first.Knock.ID, first.ContinuationToken); !errors.Is(err, ErrGone) {
		t.Fatal("stale knock")
	}
	by := Approver{Sub: "reviewer"}
	done := make(chan error, 2)
	go func() {
		_, err := u.ApproveKnock(ctx, next.Knock.ID, 1, next.UserCode, next.Knock.ApprovalDigest(), by, a, CredentialOptions{})
		done <- err
	}()
	go func() { _, err := u.DenyKnock(ctx, next.Knock.ID, 1, by); done <- err }()
	x, y := <-done, <-done
	if !(x == nil && errors.Is(y, ErrVersion) || y == nil && errors.Is(x, ErrVersion)) {
		t.Fatalf("decision race %v %v", x, y)
	}
}

func TestZeroRoleRootDelegator(t *testing.T) {
	u, ctx := newUsers(t), t.Context()
	_, root := mint(t, u, CredentialOptions{Sub: "lead", DepthRemaining: 1, MaxActiveChildren: 2, MaxInvitesHour: 2})
	by := Approver{Sub: root.Sub, CredentialID: root.ID, Delegator: true}
	a := Admission{AllowBearerKnock: true, Mode: "open"}
	admin := CredentialOptions{Roles: []string{"admins"}}
	if _, _, err := u.CreateInvite(ctx, a, by, admin, 1, 0); !errors.Is(err, ErrGrant) {
		t.Fatalf("invite with invented role: got %v, want ErrGrant", err)
	}
	k, err := u.CreateKnock(ctx, a, KnockRequest{Sub: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.ApproveKnock(ctx, k.Knock.ID, 1, k.UserCode, k.Knock.ApprovalDigest(), by, a, admin); !errors.Is(err, ErrGrant) {
		t.Fatalf("approval with invented role: got %v, want ErrGrant", err)
	}
	for _, roles := range [][]string{nil, {}} {
		if _, _, err := u.CreateInvite(ctx, a, by, CredentialOptions{Roles: roles}, 1, 0); err != nil {
			t.Fatalf("invite with roles %#v: %v", roles, err)
		}
	}
}

func TestDelegatedInviteInheritance(t *testing.T) {
	u, ctx := newUsers(t), t.Context()
	_, parent := mint(t, u, CredentialOptions{Sub: "inh-lead", DepthRemaining: 1, Sponsor: "owner", MaxActiveChildren: 2, MaxInvitesHour: 2,
		Roles: []string{"read"}, Methods: []string{"GET"}, Resources: []string{"/work/*"}, TTL: 2 * time.Hour})
	by := Approver{Sub: parent.Sub, CredentialID: parent.ID, Delegator: true}
	a := Admission{Mode: "invite-only", GlobCovers: func(p, c string) bool {
		return strings.HasSuffix(p, "/*") && strings.HasPrefix(c, strings.TrimSuffix(p, "*"))
	}}
	inv, _, err := u.CreateInvite(ctx, a, by, CredentialOptions{}, 1, 0)
	if err != nil {
		t.Fatalf("inherit invite: %v", err)
	}
	if !slices.Equal(inv.Grant.Roles, []string{"read"}) || !slices.Equal(inv.Grant.Resources, []string{"/work/*"}) || !slices.Equal(inv.Grant.Methods, []string{"GET"}) {
		t.Fatalf("unexpected inherited grant: %+v", inv.Grant)
	}
	// Explicit empty roles still drops roles without inheriting.
	dropped, _, err := u.CreateInvite(ctx, a, by, CredentialOptions{Roles: []string{}}, 1, 0)
	if err != nil || len(dropped.Grant.Roles) != 0 {
		t.Fatalf("explicit empty roles: %v %+v", err, dropped)
	}
}

func TestDelegationLimits(t *testing.T) {
	u, ctx := newUsers(t), t.Context()
	_, parent := mint(t, u, CredentialOptions{Sub: "coordinator", DepthRemaining: 2, Sponsor: "owner", MaxActiveChildren: 1, MaxInvitesHour: 2,
		Roles: []string{"read"}, Methods: []string{"GET"}, Resources: []string{"/work/*"}, TTL: 2 * time.Hour})
	by := Approver{Sub: parent.Sub, CredentialID: parent.ID, Delegator: true}
	a := Admission{AllowBearerKnock: true, Mode: "invite-only", GlobCovers: func(p, c string) bool {
		return strings.HasSuffix(p, "/*") && strings.HasPrefix(c, strings.TrimSuffix(p, "*"))
	}}
	g := CredentialOptions{Roles: []string{"read"}, Methods: []string{"GET"}, Resources: []string{"/work/a.html"}, TTL: time.Hour}
	for _, widen := range []func(*CredentialOptions){
		func(o *CredentialOptions) { o.Roles = []string{"admin"} }, func(o *CredentialOptions) { o.Resources = []string{} },
		func(o *CredentialOptions) { o.Resources = []string{"/work-extra/*"} }, func(o *CredentialOptions) { o.Methods = []string{"*"} },
		func(o *CredentialOptions) { o.Methods = []string{} }, func(o *CredentialOptions) { o.TTL = 3 * time.Hour }, func(o *CredentialOptions) { o.TTL = 25 * time.Hour },
		func(o *CredentialOptions) { o.DepthRemaining = 2 },
	} {
		bad := g
		widen(&bad)
		if _, _, err := u.CreateInvite(ctx, a, by, bad, 1, 0); !errors.Is(err, ErrGrant) {
			t.Errorf("widened grant %+v: %v", bad, err)
		}
	}
	_, token, err := u.CreateInvite(ctx, a, by, g, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.CreateKnock(ctx, a, KnockRequest{Sub: "users", Invite: token}); !errors.Is(err, ErrDelegatedSub) {
		t.Fatal("invalid invite subject")
	}
	tokens := make(chan string, 12)
	raceAgent(t, 12, 1, ErrQuota, func() error {
		_, inv, err := u.CreateInvite(ctx, a, by, g, 1, 0)
		if err == nil {
			tokens <- inv
		}
		return err
	})
	sibling := <-tokens
	raceAgent(t, 14, 1, ErrAdmission, func() error {
		_, err := u.CreateKnock(ctx, a, KnockRequest{Invite: token})
		return err
	})
	if _, err := u.CreateKnock(ctx, a, KnockRequest{Invite: sibling}); !errors.Is(err, ErrQuota) {
		t.Fatal("child quota bypass")
	}
	cs, err := u.ListCredentials(ctx)
	if err != nil || len(cs) != 2 {
		t.Fatal("credential count", err)
	}
	for _, c := range cs {
		if c.ID == parent.ID {
			continue
		}
		if c.Sub != "ag_"+c.ID || c.ParentCredID != parent.ID || c.Sponsor != "owner" || c.DelegatedBy != parent.Sub || c.DepthRemaining != 1 || c.ExpiresMS > parent.ExpiresMS {
			t.Fatal("bad child provenance or limits")
		}
		if err := u.RevokeCredential(ctx, c.ID, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := u.PruneAgents(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err := u.CreateInvite(ctx, a, by, g, 1, 0); !errors.Is(err, ErrQuota) {
		t.Fatal("pruning reset hourly quota", err)
	}
}

func TestRevokePendingDelegations(t *testing.T) {
	u, ctx := newUsers(t), t.Context()
	_, root := mint(t, u, CredentialOptions{Sub: "root"})
	_, child := mint(t, u, CredentialOptions{ParentCredID: root.ID, Sub: "child", DepthRemaining: 1, MaxActiveChildren: 2, MaxInvitesHour: 2})
	a := Admission{AllowBearerKnock: true, Mode: "open"}
	by := Approver{Sub: child.Sub, CredentialID: child.ID, Delegator: true}
	_, inv, err := u.CreateInvite(ctx, a, by, CredentialOptions{}, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	k, err := u.CreateKnock(ctx, a, KnockRequest{Sub: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.ApproveKnock(ctx, k.Knock.ID, 1, k.UserCode, k.Knock.ApprovalDigest(), by, a, CredentialOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := u.RevokeCredential(ctx, root.ID, true); err != nil {
		t.Fatal(err)
	}
	if invites, err := u.ListInvites(ctx); err != nil || len(invites) != 0 {
		t.Fatal("invite survived cascade")
	}
	if _, err := u.CreateKnock(ctx, a, KnockRequest{Invite: inv}); !errors.Is(err, ErrAdmission) {
		t.Fatal("revoked invite redeemed")
	}
	if _, err := u.PollKnock(ctx, k.Knock.ID, k.ContinuationToken); !errors.Is(err, ErrAdmission) {
		t.Fatal("revoked approval redeemed")
	}
}

func TestExpiredIssuerBlocksBothRedemptions(t *testing.T) {
	ctx, u := t.Context(), newUsers(t)
	a := Admission{AllowBearerKnock: true, Mode: "open"}
	_, parent := mint(t, u, CredentialOptions{Sub: "parent", DepthRemaining: 1, MaxActiveChildren: 2, MaxInvitesHour: 2})
	by := Approver{Sub: parent.Sub, CredentialID: parent.ID, Delegator: true}
	_, token, err := u.CreateInvite(ctx, a, by, CredentialOptions{}, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	k, err := u.CreateKnock(ctx, a, KnockRequest{Sub: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.ApproveKnock(ctx, k.Knock.ID, 1, k.UserCode, k.Knock.ApprovalDigest(), by, a, CredentialOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := u.DB.Exec("UPDATE agent_credentials SET expires_ms=1 WHERE id=?", parent.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := u.PollKnock(ctx, k.Knock.ID, k.ContinuationToken); err != ErrAdmission {
		t.Fatal("expired issuer approved worker", err)
	}
	if _, err := u.CreateKnock(ctx, a, KnockRequest{Invite: token}); err != ErrAdmission {
		t.Fatal("expired issuer invite", err)
	}
	if cs, err := u.ListCredentials(ctx); err != nil || len(cs) != 1 {
		t.Fatal("unexpected worker", err)
	}
}
