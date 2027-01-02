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
	for _, g := range []CredentialOptions{{}, {Sub: "alice"}} {
		if _, err := approve(knock("alice"), delegator, g); !errors.Is(err, ErrSubTaken) {
			t.Errorf("a delegator approving a knock for an account's name with %+v: %v, want ErrSubTaken", g, err)
		}
	}
	if _, _, err := u.CreateInvite(ctx, a, delegator, CredentialOptions{Sub: "alice"}, 1, 0); !errors.Is(err, ErrSubTaken) {
		t.Errorf("a delegator's invite bound to an account's name: %v, want ErrSubTaken", err)
	}
	// Its own name is not a new one.
	if _, _, err := u.CreateInvite(ctx, a, delegator, CredentialOptions{Sub: "lead"}, 1, 0); err != nil {
		t.Errorf("a delegator's invite in its own name: %v", err)
	}

	// An invite that leaves the name to its holder does not leave them an account's.
	for name, by := range map[string]Approver{"an operator's": operator, "a delegator's": delegator} {
		_, token, err := u.CreateInvite(ctx, a, by, CredentialOptions{}, 2, 0)
		if err != nil {
			t.Fatal(name, err)
		}
		if _, err := u.CreateKnock(ctx, a, KnockRequest{Invite: token, Sub: "alice"}); !errors.Is(err, ErrAdmission) {
			t.Errorf("%s open invite redeemed as an account's name: %v, want ErrAdmission", name, err)
		}
		out, err := u.CreateKnock(ctx, a, KnockRequest{Invite: token, Sub: "helper"})
		if err != nil || out.Credential == nil || out.Credential.Sub != "helper" {
			t.Errorf("%s open invite redeemed as a new name: %v", name, err)
		}
	}
	// A name bound by a delegator that has since become an account's is refused as any other.
	_, token, err := u.CreateInvite(ctx, a, delegator, CredentialOptions{Sub: "bob"}, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := u.Upsert(ctx, User{Sub: "bob"}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := u.CreateKnock(ctx, a, KnockRequest{Invite: token}); !errors.Is(err, ErrAdmission) {
		t.Errorf("an invite whose name became an account's: %v, want ErrAdmission", err)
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
