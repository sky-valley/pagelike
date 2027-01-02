package identity

import (
	"errors"
	"strings"
	"testing"
)

// A site's rules name people, so whoever carries a person's name has what
// the rules give that person. A requester picks the name it asks for; only
// an operator who says the name themselves gives an agent an account's.
func TestAnAgentTakesAnAccountsNameOnlyOnAnOperatorsWord(t *testing.T) {
	u, ctx := newUsers(t), t.Context()
	if err := u.Upsert(ctx, User{Sub: "alice", Roles: []string{"admin"}}, ""); err != nil {
		t.Fatal(err)
	}
	a := Admission{AllowBearerKnock: true, Mode: "open", GlobCovers: func(p, c string) bool {
		return strings.HasSuffix(p, "/*") && strings.HasPrefix(c, strings.TrimSuffix(p, "*"))
	}}
	operator := Approver{Sub: "operator"}
	knock := func(sub string) *AdmissionResult {
		t.Helper()
		out, err := u.CreateKnock(ctx, a, KnockRequest{Sub: sub})
		if err != nil {
			t.Fatalf("a knock for %q tells its requester %v", sub, err)
		}
		return out
	}
	approve := func(out *AdmissionResult, by Approver, g CredentialOptions) (*Knock, error) {
		return u.ApproveKnock(ctx, out.Knock.ID, 1, out.UserCode, out.Knock.ApprovalDigest(), by, a, g)
	}

	// The requester learns nothing; the reviewer is shown what is asked.
	asked := knock("alice")
	fresh := knock("runner")
	listed, err := u.ListKnocks(ctx)
	if err != nil || len(listed) != 2 {
		t.Fatal(len(listed), err)
	}
	for _, k := range listed {
		if want := k.Grant.Sub == "alice"; k.AccountName != want {
			t.Errorf("the list says %q is an account's name: %v, want %v", k.Grant.Sub, k.AccountName, want)
		}
		if !k.Grant.Unrestricted() {
			t.Errorf("a knock for %q that asks for no limit is not listed as unrestricted", k.Grant.Sub)
		}
	}
	if (CredentialOptions{Methods: []string{"GET"}}).Unrestricted() {
		t.Error("a grant held to GET reads as unrestricted")
	}
	if k, err := u.GetKnock(ctx, asked.Knock.ID); err != nil || !k.AccountName {
		t.Errorf("one knock read alone does not say its name is an account's: %v", err)
	}

	// Approved as asked, the stranger would be alice.
	if _, err := approve(asked, operator, CredentialOptions{}); !errors.Is(err, ErrSubTaken) {
		t.Fatalf("approving a knock for an account's name as asked: %v, want ErrSubTaken", err)
	}
	if k, err := u.GetKnock(ctx, asked.Knock.ID); err != nil || k.Status != "pending" || k.Version != 1 {
		t.Fatalf("a refused approval changed the knock: %+v %v", k, err)
	}
	if _, err := approve(fresh, operator, CredentialOptions{}); err != nil {
		t.Fatalf("a knock for a name nobody has: %v", err)
	}
	// The operator may give it another name, or say the account's themselves.
	if k, err := approve(asked, operator, CredentialOptions{Sub: "alice-agent"}); err != nil || k.Grant.Sub != "alice-agent" {
		t.Fatalf("approving under another name: %+v %v", k, err)
	}
	if k, err := approve(knock("alice"), operator, CredentialOptions{Sub: "alice"}); err != nil || k.Grant.Sub != "alice" {
		t.Fatalf("an operator naming the account themselves: %+v %v", k, err)
	}

	// An agent that delegates never hands out an account's name, asked or said.
	_, lead := mint(t, u, CredentialOptions{Sub: "lead", DepthRemaining: 2, MaxActiveChildren: 8, MaxInvitesHour: 8, Resources: []string{"/tasks/*"}})
	delegator := Approver{Sub: lead.Sub, CredentialID: lead.ID, Delegator: true}
	pending := knock("alice")
	for _, sub := range []string{"alice", "lead", "reviewer"} {
		if _, err := approve(pending, delegator, CredentialOptions{Sub: sub}); !errors.Is(err, ErrDelegatedSub) {
			t.Errorf("delegated approval as %q: %v", sub, err)
		}
		if _, _, err := u.CreateInvite(ctx, a, delegator, CredentialOptions{Sub: sub}, 1, 0); !errors.Is(err, ErrDelegatedSub) {
			t.Errorf("delegated invite as %q: %v", sub, err)
		}
	}
	k, err := approve(pending, delegator, CredentialOptions{Resources: []string{"/tasks/*"}})
	if err != nil || k.Grant.Sub != "" || k.AccountName {
		t.Fatalf("delegated approval should leave the name empty: %+v %v", k, err)
	}
	out, err := u.PollKnock(ctx, k.ID, pending.ContinuationToken)
	if err != nil || out.Credential.Sub != "ag_"+out.Credential.ID || len(out.Credential.Sub) != 35 {
		t.Fatalf("delegated claim should assign a new name: %v", err)
	}

	// An open operator invite refuses accounts without disclosing why.
	_, token, err := u.CreateInvite(ctx, a, operator, CredentialOptions{}, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.CreateKnock(ctx, a, KnockRequest{Invite: token, Sub: "alice"}); !errors.Is(err, ErrAdmission) {
		t.Errorf("open invite as an account: %v", err)
	}
	if out, err := u.CreateKnock(ctx, a, KnockRequest{Invite: token, Sub: "helper"}); err != nil || out.Credential.Sub != "helper" {
		t.Errorf("open invite as a new name: %v", err)
	}

	// Account creation after issuance cannot change a delegated invite.
	_, token, err = u.CreateInvite(ctx, a, delegator, CredentialOptions{}, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := u.Upsert(ctx, User{Sub: "bob"}, ""); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"bob", "helper"} {
		if _, err := u.CreateKnock(ctx, a, KnockRequest{Invite: token, Sub: sub}); !errors.Is(err, ErrDelegatedSub) {
			t.Errorf("delegated redemption as %q: %v", sub, err)
		}
	}
	if out, err := u.CreateKnock(ctx, a, KnockRequest{Invite: token}); err != nil || out.Credential.Sub != "ag_"+out.Credential.ID {
		t.Errorf("unnamed delegated redemption: %v", err)
	}
	// The operator's own invite carries the name the operator gave it.
	_, token, err = u.CreateInvite(ctx, a, operator, CredentialOptions{Sub: "alice"}, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := u.CreateKnock(ctx, a, KnockRequest{Invite: token}); err != nil || out.Credential.Sub != "alice" {
		t.Errorf("an operator's invite bound to an account's name: %v", err)
	}
}

func TestAnAgentTakesAnActiveAgentNameOnlyOnAnOperatorsWord(t *testing.T) {
	u, ctx := newUsers(t), t.Context()
	a := Admission{AllowBearerKnock: true, Mode: "open", GlobCovers: func(p, c string) bool {
		return strings.HasSuffix(p, "/*") && strings.HasPrefix(c, strings.TrimSuffix(p, "*"))
	}}
	operator := Approver{Sub: "operator"}
	_, lead := mint(t, u, CredentialOptions{Sub: "lead", DepthRemaining: 1, MaxActiveChildren: 2, MaxInvitesHour: 2})
	_, revoked := mint(t, u, CredentialOptions{Sub: "revoked-agent"})
	if err := u.RevokeCredential(ctx, revoked.ID, false); err != nil {
		t.Fatal(err)
	}
	_, expired := mint(t, u, CredentialOptions{Sub: "expired-agent"})
	if _, err := u.DB.ExecContext(ctx, `UPDATE agent_credentials SET expires_ms=1 WHERE id=?`, expired.ID); err != nil {
		t.Fatal(err)
	}
	if err := u.Upsert(ctx, User{Sub: "both"}, ""); err != nil {
		t.Fatal(err)
	}
	mint(t, u, CredentialOptions{Sub: "both"})

	knock := func(sub string) *AdmissionResult {
		t.Helper()
		out, err := u.CreateKnock(ctx, a, KnockRequest{Sub: sub})
		if err != nil {
			t.Fatalf("knock for %q failed: %v", sub, err)
		}
		return out
	}
	approve := func(out *AdmissionResult, by Approver, g CredentialOptions) (*Knock, error) {
		return u.ApproveKnock(ctx, out.Knock.ID, 1, out.UserCode, out.Knock.ApprovalDigest(), by, a, g)
	}

	asked := knock("lead")
	both := knock("both")
	oldRevoked := knock("revoked-agent")
	oldExpired := knock("expired-agent")
	listed, err := u.ListKnocks(ctx)
	if err != nil || len(listed) != 4 {
		t.Fatal(len(listed), err)
	}
	for _, k := range listed {
		wantAccount := k.Grant.Sub == "both"
		wantAgent := k.Grant.Sub == "lead" || k.Grant.Sub == "both"
		if k.AccountName != wantAccount || k.AgentName != wantAgent {
			t.Errorf("sub=%q account=%v(want %v) agent=%v(want %v)", k.Grant.Sub, k.AccountName, wantAccount, k.AgentName, wantAgent)
		}
	}
	if k, err := u.GetKnock(ctx, asked.Knock.ID); err != nil || k.AccountName || !k.AgentName {
		t.Fatalf("GetKnock(lead): %+v %v", k, err)
	}
	if _, err := approve(asked, operator, CredentialOptions{}); !errors.Is(err, ErrSubTaken) {
		t.Fatalf("approve lead as asked: %v, want ErrSubTaken", err)
	}
	if k, err := u.GetKnock(ctx, asked.Knock.ID); err != nil || k.Status != "pending" || k.Version != 1 {
		t.Fatalf("refused approval mutated knock: %+v %v", k, err)
	}
	if k, err := approve(oldRevoked, operator, CredentialOptions{}); err != nil || k.AgentName {
		t.Fatalf("revoked credential blocked reuse: %+v %v", k, err)
	}
	if k, err := approve(oldExpired, operator, CredentialOptions{}); err != nil || k.AgentName {
		t.Fatalf("expired credential blocked reuse: %+v %v", k, err)
	}
	if k, err := approve(asked, operator, CredentialOptions{Sub: "lead-helper"}); err != nil || k.AgentName || k.Grant.Sub != "lead-helper" {
		t.Fatalf("approve under another name: %+v %v", k, err)
	}
	if k, err := approve(knock("lead"), operator, CredentialOptions{Sub: "lead"}); err != nil || !k.AgentName || k.Grant.Sub != "lead" {
		t.Fatalf("explicit operator approval for lead: %+v %v", k, err)
	}
	delegator := Approver{Sub: lead.Sub, CredentialID: lead.ID, Delegator: true}
	if k, err := approve(both, delegator, CredentialOptions{}); err != nil || k.AccountName || k.AgentName || k.Grant.Sub != "" {
		t.Fatalf("delegated approval should clear both flags: %+v %v", k, err)
	}

	_, token, err := u.CreateInvite(ctx, a, operator, CredentialOptions{}, 3, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.CreateKnock(ctx, a, KnockRequest{Invite: token, Sub: "lead"}); !errors.Is(err, ErrSubTaken) {
		t.Fatalf("open invite as active agent lead: %v, want ErrSubTaken", err)
	}
	if out, err := u.CreateKnock(ctx, a, KnockRequest{Invite: token, Sub: "revoked-agent"}); err != nil || out.Credential.Sub != "revoked-agent" {
		t.Fatalf("open invite reusing revoked agent name: %v", err)
	}
	if out, err := u.CreateKnock(ctx, a, KnockRequest{Invite: token, Sub: "expired-agent"}); err != nil || out.Credential.Sub != "expired-agent" {
		t.Fatalf("open invite reusing expired agent name: %v", err)
	}
}

func TestReservedDelegatedSubject(t *testing.T) {
	u, ctx := newUsers(t), t.Context()
	for _, sub := range []string{"ag_child", "Ag_child", "AG_child"} {
		if _, _, err := u.CreateBearerCredential(ctx, CredentialOptions{Sub: sub}); !errors.Is(err, ErrInvalidSub) {
			t.Errorf("operator chose %q: %v", sub, err)
		}
		if err := u.Upsert(ctx, User{Sub: sub}, ""); !errors.Is(err, ErrInvalidSub) {
			t.Errorf("account chose %q: %v", sub, err)
		}
		if err := u.SetLink(ctx, Link{Issuer: "https://issuer.example", IdPSub: "person", Sub: sub}); !errors.Is(err, ErrInvalidSub) {
			t.Errorf("identity link chose %q: %v", sub, err)
		}
	}
}
