package identity

import (
	"database/sql"
	"errors"
	"testing"
	"time"
)

func agentObjects(t *testing.T, u *Users) int {
	t.Helper()
	var n int
	if err := u.DB.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name LIKE 'agent_%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A site's database has agent tables from its first credential, knock or
// invite, and none before. Signing people in, the janitor's prune, deleting
// an account and every read of agent state leave a site without them as it
// was, and answer as a site that has none of what was asked for.
func TestAgentTablesComeWithTheFirstAgentState(t *testing.T) {
	ctx, u := t.Context(), newUsers(t)
	if err := u.Upsert(ctx, User{Sub: "alice"}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := u.Login(ctx, "", &Identity{Sub: "alice"}, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := u.PruneAgents(ctx); err != nil {
		t.Errorf("prune on a site without agents: %v", err)
	}
	if cs, err := u.ListCredentials(ctx); err != nil || len(cs) != 0 {
		t.Errorf("credentials on a site without agents: %v %v", cs, err)
	}
	if ks, err := u.ListKnocks(ctx); err != nil || len(ks) != 0 {
		t.Errorf("knocks on a site without agents: %v %v", ks, err)
	}
	if vs, err := u.ListInvites(ctx); err != nil || len(vs) != 0 {
		t.Errorf("invites on a site without agents: %v %v", vs, err)
	}
	if _, err := u.GetKnock(ctx, "nobody"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("a knock on a site without agents: %v", err)
	}
	if _, err := u.GetCredential(ctx, "nobody"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("a credential on a site without agents: %v", err)
	}
	if _, err := u.ResolveBearer(ctx, agentToken("agt_")); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("a bearer on a site without agents: %v", err)
	}
	if _, err := u.PollKnock(ctx, "nobody", agentToken("kct_")); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("a poll on a site without agents: %v", err)
	}
	if u.CredentialActive(ctx, "nobody") || u.AgentsInUse(ctx) {
		t.Error("a site without agents says it has one")
	}
	if err := u.RevokeCredential(ctx, "nobody", true); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("revoking on a site without agents: %v", err)
	}
	if _, err := u.CreateKnock(ctx, Admission{AllowBearerKnock: true, Mode: "closed", KnockTTL: time.Minute}, KnockRequest{Sub: "runner"}); !errors.Is(err, ErrAdmission) {
		t.Errorf("a knock at a closed door: %v", err)
	}
	if err := u.Delete(ctx, "alice"); err != nil {
		t.Errorf("deleting an account on a site without agents: %v", err)
	}
	if n := agentObjects(t, u); n != 0 {
		t.Fatalf("a site nobody gave an agent has %d agent tables and indexes", n)
	}

	// The command line mints in another process: this one sees it at once.
	cli := &Users{DB: u.DB}
	token, c, err := cli.CreateBearerCredential(ctx, CredentialOptions{Sub: "runner"})
	if err != nil {
		t.Fatal(err)
	}
	if agentObjects(t, u) == 0 {
		t.Fatal("a first credential made no tables")
	}
	if pr, err := u.ResolveBearer(ctx, token); err != nil || pr.Sub != "runner" || !u.AgentsInUse(ctx) || !u.CredentialActive(ctx, c.ID) {
		t.Errorf("the credential another process made: %v %v", pr, err)
	}
	if err := u.PruneAgents(ctx); err != nil {
		t.Error(err)
	}
	if err := u.RevokeCredential(ctx, c.ID, false); err != nil {
		t.Fatal(err)
	}
	if !u.AgentsInUse(ctx) || u.CredentialActive(ctx, c.ID) {
		t.Fatal("a retained credential counts for discovery only")
	}
	if _, err := u.DB.Exec(`UPDATE agent_credentials SET revoked_ms=1 WHERE id=?`, c.ID); err != nil {
		t.Fatal(err)
	}
	if err := u.PruneAgents(ctx); err != nil || u.AgentsInUse(ctx) {
		t.Fatalf("discovery after pruning the last credential: %v", err)
	}
}
