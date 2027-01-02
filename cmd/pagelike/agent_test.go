package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sky-valley/pagelike/internal/identity"
	"github.com/sky-valley/pagelike/internal/site"
)

func TestTokenAndPortableSite(t *testing.T) {
	ctx := t.Context()
	data := t.TempDir()
	reg, err := site.NewRegistry(data)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	src, err := reg.Create(ctx, "source", site.Settings{})
	if err != nil {
		t.Fatal(err)
	}
	if a := src.Settings().AgentAuth; a.KnockMode != "closed" || a.MaxPending != 64 {
		t.Fatal("unexpected admission defaults")
	}
	gen, err := src.Store.Generation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var out, note strings.Builder
	run := func(action string, args ...string) {
		t.Helper()
		out.Reset()
		note.Reset()
		if err := cmdToken(append([]string{action, "--data", data, "--site", "source"}, args...), &out, &note); err != nil {
			t.Fatal(err)
		}
	}
	run("create", "--sub", "agent-subject", "--sponsor", "operator", "--roles", "reader,editor", "--methods", "GET,PUT", "--resources", "/a/*,/b", "--label", "example-worker", "--max-depth", "2", "--max-children", "3", "--max-invites-hour", "4", "--ttl", "0")
	token := strings.TrimSpace(out.String())
	if !strings.HasPrefix(token, "agt_") || len(strings.Fields(out.String())) != 1 || !strings.Contains(note.String(), "never expires") {
		t.Fatal("expected one token and a separate no-expiry warning")
	}
	sum := sha256.Sum256([]byte(token))
	hash := hex.EncodeToString(sum[:])
	secretFree := func(s string) {
		t.Helper()
		if strings.Contains(s, token) || strings.Contains(s, hash) {
			t.Fatal("leaked token or hash")
		}
	}
	secretFree(note.String())
	pr, err := src.Users.ResolveBearer(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	c, err := src.Users.GetCredential(ctx, pr.CredentialID)
	if err != nil || c.Sponsor != "operator" || c.DepthRemaining != 2 || c.MaxActiveChildren != 3 || c.MaxInvitesHour != 4 || c.ExpiresMS != 0 {
		t.Fatal("credential options not persisted")
	}
	run("list")
	secretFree(out.String() + note.String())
	for _, want := range []string{c.ID, "agent-subject", "example-worker", "reader,editor", "/a/*,/b", "GET,PUT"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing list field %q", want)
		}
	}
	policy := identity.Admission{AllowBearerKnock: true, Mode: "open"}
	knock, err := src.Users.CreateKnock(ctx, policy, identity.KnockRequest{Sub: "private-knock", Message: "private-purpose"})
	if err != nil {
		t.Fatal(err)
	}
	invite, inv, err := src.Users.CreateInvite(ctx, policy, identity.Approver{Sub: "operator"}, identity.CredentialOptions{Label: "private-invite"}, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.Store.DB().Exec("INSERT INTO agent_nonces VALUES ('example','private-nonce',9999999999999)"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := cmdPortable("export", []string{"--data", data, "--site", "source", "--out", dir}); err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile(filepath.Join(dir, "pagelike-export.json"))
	if err != nil {
		t.Fatal(err)
	}
	secretFree(string(manifest))
	for _, bad := range []string{c.ID, c.Prefix, c.Label, c.Sub, knock.Knock.ID, knock.ContinuationToken, knock.UserCode, invite.ID, inv, "private-knock", "private-purpose", "private-invite", "private-nonce", "agent_auth", "knock_mode"} {
		if strings.Contains(string(manifest), bad) {
			t.Fatal("credential metadata leaked in export")
		}
	}
	dst, err := reg.Create(ctx, "dest", site.Settings{AgentAuth: &site.AgentAuthSettings{KnockMode: "open"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := site.Import(ctx, dst, dir, site.ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	if dst.Settings().AgentAuth.KnockMode != "closed" || dst.Users.CredentialActive(ctx, c.ID) {
		t.Fatal("unsafe import")
	}
	run("revoke", c.ID, "--cascade")
	secretFree(out.String() + note.String())
	if src.Users.CredentialActive(ctx, c.ID) {
		t.Fatal("CLI revoke had no effect")
	}
	if err := src.Users.PruneAgents(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := src.Store.Generation(ctx); err != nil || got != gen {
		t.Fatal("credential operations changed generation")
	}
	if docs, err := src.Store.List(ctx, "/", true); err != nil || len(docs) != 0 {
		t.Fatal("credential operations created documents")
	}
}

func TestAgentCLI(t *testing.T) {
	ctx, data := t.Context(), t.TempDir()
	reg, err := site.NewRegistry(data)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	st, err := reg.Create(ctx, "test", site.Settings{})
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr strings.Builder
	run := func(args ...string) error {
		stdout.Reset()
		stderr.Reset()
		return cmdAgent(append(args, "--site", "test", "--data", data), &stdout, &stderr)
	}
	if err := run("agent", "config", "--knock-mode", "open", "--max-pending", "2", "--knock-ttl", "3m", "--default-worker-ttl", "1h", "--max-child-ttl", "2h", "--allow-bearer-knock=true"); err != nil || !strings.Contains(stderr.String(), "warning") {
		t.Fatal("config", err)
	}
	if err := run("agent", "config", "--max-child-ttl", "25h"); err == nil {
		t.Fatal("excessive TTL accepted")
	}
	if err := run("agent", "config", "--allow-bearer-knock=false"); err != nil {
		t.Fatal(err)
	}
	reg2, s, err := openSite(ctx, data, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer reg2.Close()
	a := s.Settings().AgentAuth
	if a.KnockMode != "open" || a.MaxPending != 2 || a.KnockTTL != "3m" || a.DefaultWorkerTTL != "1h" || a.MaxChildTTL != "2h" || a.AllowBearerKnock {
		t.Fatal("config not persisted")
	}
	if err := run("agent", "config", "--allow-bearer-knock=true"); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"approve", "deny"} {
		result, err := st.Users.CreateKnock(ctx, identity.Admission{AllowBearerKnock: true, Mode: "open"}, identity.KnockRequest{Sub: "runner", Label: "review"})
		if err != nil {
			t.Fatal(err)
		}
		id := result.Knock.ID
		digest := result.Knock.ApprovalDigest()
		if err := run("knock", "list"); err != nil || !strings.Contains(stdout.String(), id) || !strings.Contains(stdout.String(), "digest="+digest) || strings.Contains(stdout.String(), result.UserCode) || strings.Contains(stdout.String(), result.ContinuationToken) {
			t.Fatal("bad CLI list", err)
		}
		if action == "approve" {
			if err := run("knock", "approve", id, "--digest", digest); err == nil {
				t.Fatal("blind approval")
			}
			if err := run("knock", "approve", id, "--code", result.UserCode); err == nil || !strings.Contains(err.Error(), "--digest") {
				t.Fatal("missing digest", err)
			}
			if err := run("knock", "approve", id, "--code", result.UserCode, "--digest", "sha256:"+strings.Repeat("0", 64)); err != identity.ErrDigest {
				t.Fatal("wrong digest", err)
			}
			err = run("knock", "approve", id, "--code", result.UserCode, "--digest", digest, "--sub", "approved", "--resources", "/work/*", "--roles", "reader", "--methods", "GET", "--ttl", "1h")
		} else {
			err = run("knock", "deny", id)
		}
		if err != nil {
			t.Fatal(err)
		}
		out, err := st.Users.PollKnock(ctx, id, result.ContinuationToken)
		if action == "approve" {
			if err != nil || out.Credential.Sub != "approved" || out.Credential.ExpiresMS-out.Credential.CreatedMS != 3600000 || out.Credential.Methods[0] != "GET" {
				t.Fatal("CLI grant failed", err)
			}
		} else if err != identity.ErrAdmission {
			t.Fatal("CLI deny failed", err)
		}
	}
}

func TestAgentSigningCLI(t *testing.T) {
	var out, note strings.Builder
	run := func(args ...string) error {
		out.Reset()
		note.Reset()
		return cmdAgent(append([]string{"agent"}, args...), &out, &note)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "key.pem")
	generate := func(force bool) identity.PublicKey {
		t.Helper()
		args := []string{"keygen", "--out", path}
		if force {
			args = append(args, "--force")
		}
		if err := run(args...); err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(path)
		if err != nil || st.Mode().Perm() != 0600 {
			t.Fatal("unsafe private key file")
		}
		priv, err := readAgentKey(path)
		if err != nil {
			t.Fatal(err)
		}
		var key identity.PublicKey
		if err := json.Unmarshal([]byte(out.String()), &key); err != nil || key.KeyID == "" || !strings.Contains(note.String(), path) {
			t.Fatal("missing public key output")
		}
		for _, bad := range []string{"PRIVATE KEY", `"d":`, base64.RawURLEncoding.EncodeToString(priv.Seed())} {
			if strings.Contains(out.String()+note.String(), bad) {
				t.Fatal("private key output")
			}
		}
		return key
	}
	old := generate(false)
	if err := run("keygen", "--out", path); err == nil {
		t.Fatal("overwrote existing key")
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	key := generate(true)
	if old.KeyID == key.KeyID {
		t.Fatal("force did not replace key")
	}
	const target = "http://example.org/work?x=1"
	const body = "payload\x00\n"
	file := filepath.Join(dir, "body")
	if err := os.WriteFile(file, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"sign", "--key", path, "--method", "PUT", "--url", target, "--header", "X-Test: first", "--header", "X-Test: second", "--sign-header", "X-Test"}
	if err := run(append(args, "--body-file", file, "--format", "json")...); err != nil {
		t.Fatal(err)
	}
	verify := func(data string) {
		t.Helper()
		fields := map[string]string{}
		if err := json.Unmarshal([]byte(data), &fields); err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest("PUT", target, strings.NewReader(body))
		for k, v := range fields {
			req.Header.Set(k, v)
		}
		sig, err := identity.ParseSignature(req, false, time.Now())
		if err != nil || sig.VerifyKey(string(key.JWK)) != nil || !strings.Contains(fields["Signature-Input"], `"x-test"`) || fields["X-Test"] != "first, second" {
			t.Fatal("CLI signature invalid", err)
		}
		sum := sha256.Sum256([]byte(body))
		if _, err := sig.VerifyBody(sum[:], int64(len(body))); err != nil {
			t.Fatal(err)
		}
	}
	verify(out.String())
	out.Reset()
	if err := agentSign(flag.NewFlagSet("sign", flag.ContinueOnError), append(args[1:], "--body-stdin", "--format", "json"), strings.NewReader(body), &out); err != nil {
		t.Fatal(err)
	}
	verify(out.String())
	if err := run(append(args, "--body-file", file, "--body-stdin")...); err == nil {
		t.Fatal("ambiguous body")
	}
	if err := run(args...); err != nil || !strings.Contains(out.String(), "Signature-Input: ") || strings.Contains(out.String(), "Content-Digest") {
		t.Fatal("header format", err)
	}
	if err := run(append(args, "--format", "curl", "--header", "X-Note: it's")...); err != nil || !strings.Contains(out.String(), "-H 'Signature: ") || !strings.Contains(out.String(), `it'\''s`) {
		t.Fatal("curl quoting", err)
	}
}

func TestSignedAgentManagementCLI(t *testing.T) {
	ctx, data := t.Context(), t.TempDir()
	reg, err := site.NewRegistry(data)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	st, err := reg.Create(ctx, "test", site.Settings{})
	if err != nil {
		t.Fatal(err)
	}
	var out, note strings.Builder
	path := filepath.Join(t.TempDir(), "key.pem")
	if err := cmdAgent([]string{"agent", "keygen", "--out", path}, &out, &note); err != nil {
		t.Fatal(err)
	}
	var key identity.PublicKey
	if err := json.Unmarshal([]byte(out.String()), &key); err != nil {
		t.Fatal(err)
	}
	priv, err := readAgentKey(path)
	if err != nil {
		t.Fatal(err)
	}
	proof := func(method, path, body string) *identity.SignatureProof {
		t.Helper()
		r, _ := http.NewRequest(method, "http://example.org/-pagelike/agent/"+path, strings.NewReader(body))
		now := time.Now()
		if err := identity.SignRequest(r, priv, []byte(body), now); err != nil {
			t.Fatal(err)
		}
		sig, err := identity.ParseSignature(r, false, now)
		if err != nil || sig.VerifyKey(string(key.JWK)) != nil {
			t.Fatal("signature", err)
		}
		sum := sha256.Sum256([]byte(body))
		p, err := sig.VerifyBody(sum[:], int64(len(body)))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	knock, err := st.Users.CreateKnock(ctx, identity.Admission{Mode: "open"}, identity.KnockRequest{Sub: "runner", Proof: proof("POST", "knock", `{"sub":"runner","public_key":`+string(key.JWK)+`}`)})
	if err != nil {
		t.Fatal(err)
	}
	id := knock.Knock.ID
	flags := []string{"--site", "test", "--data", data}
	for _, args := range [][]string{{"knock", "list"}, {"knock", "approve", id, "--code", knock.UserCode, "--digest", knock.Knock.ApprovalDigest()}} {
		out.Reset()
		if err := cmdAgent(append(args, flags...), &out, &note); err != nil || !strings.Contains(out.String(), key.KeyID) || !strings.Contains(out.String(), "auth_kind=http-sig") {
			t.Fatal("knock management", err)
		}
	}
	result, err := st.Users.PollSignedKnock(ctx, id, proof("GET", "knock/"+id, ""))
	if err != nil || result.AccessToken != "" {
		t.Fatal("signed claim", err)
	}
	out.Reset()
	if err := cmdToken(append([]string{"list"}, flags...), &out, &note); err != nil || !strings.Contains(out.String(), key.KeyID) || !strings.Contains(out.String(), "auth_kind=http-sig") {
		t.Fatal("credential list", err)
	}
	dest := t.TempDir()
	if err := cmdPortable("export", append(flags, "--out", dest)); err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile(filepath.Join(dest, "pagelike-export.json"))
	if err != nil || strings.Contains(string(manifest), key.KeyID) || strings.Contains(string(manifest), "agent_") {
		t.Fatal("agent export", err)
	}
}

// The list is all a reviewer at a terminal reads before approving: it has
// to say when a request asks to be an existing person, and when its empty
// lists mean no limit at all.
func TestKnockReviewSaysWhatIsAsked(t *testing.T) {
	ctx, data := t.Context(), t.TempDir()
	reg, err := site.NewRegistry(data)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	st, err := reg.Create(ctx, "test", site.Settings{})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Users.Upsert(ctx, identity.User{Sub: "alice"}, ""); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr strings.Builder
	run := func(args ...string) error {
		stdout.Reset()
		stderr.Reset()
		return cmdAgent(append(args, "--site", "test", "--data", data), &stdout, &stderr)
	}
	policy := identity.Admission{AllowBearerKnock: true, Mode: "open"}
	narrow, err := st.Users.CreateKnock(ctx, policy, identity.KnockRequest{Sub: "runner", Methods: []string{"GET"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := run("knock", "list"); err != nil || !strings.Contains(stdout.String(), "sub=runner\tsub_is_account=false\tsub_is_agent=false\tunrestricted=false\t") || stderr.Len() != 0 {
		t.Fatalf("a narrow request for a new name: %v\n%s\n%s", err, stdout.String(), stderr.String())
	}
	if err := run("knock", "deny", narrow.Knock.ID); err != nil {
		t.Fatal(err)
	}
	wide, err := st.Users.CreateKnock(ctx, policy, identity.KnockRequest{Sub: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	id, digest := wide.Knock.ID, wide.Knock.ApprovalDigest()
	if err := run("knock", "list"); err != nil || !strings.Contains(stdout.String(), "sub=alice\tsub_is_account=true\tsub_is_agent=false\tunrestricted=true\t") {
		t.Fatalf("a request for an account's name with no limit is listed as\n%s", stdout.String())
	}
	if warned := stderr.String(); strings.Count(warned, "warning: "+id) != 2 || !strings.Contains(warned, "existing account") || !strings.Contains(warned, "no limit") {
		t.Fatalf("the list warns %q", warned)
	}
	err = run("knock", "approve", id, "--code", wide.UserCode, "--digest", digest)
	if err == nil || !strings.Contains(err.Error(), "--sub alice") {
		t.Fatalf("approving it as asked: %v", err)
	}
	if err := run("knock", "approve", id, "--code", wide.UserCode, "--digest", digest, "--sub", "alice-agent", "--methods", "GET"); err != nil {
		t.Fatal(err)
	}
	out, err := st.Users.PollKnock(ctx, id, wide.ContinuationToken)
	if err != nil || out.Credential.Sub != "alice-agent" || len(out.Credential.Methods) != 1 {
		t.Fatalf("approved under another name: %v", err)
	}
	if err := run("knock", "list"); err != nil || stderr.Len() != 0 {
		t.Fatalf("a decided knock still warns: %v %q", err, stderr.String())
	}
	if _, _, err := st.Users.CreateBearerCredential(ctx, identity.CredentialOptions{Sub: "lead"}); err != nil {
		t.Fatal(err)
	}
	leadKnock, err := st.Users.CreateKnock(ctx, policy, identity.KnockRequest{Sub: "lead", Methods: []string{"GET"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := run("knock", "list"); err != nil || !strings.Contains(stdout.String(), "sub=lead\tsub_is_account=false\tsub_is_agent=true\tunrestricted=false\t") {
		t.Fatalf("a request for an active agent's name is listed as\n%s", stdout.String())
	}
	if warned := stderr.String(); strings.Count(warned, "warning: "+leadKnock.Knock.ID) != 1 || !strings.Contains(warned, "active agent credential") {
		t.Fatalf("the list warns %q", warned)
	}
	err = run("knock", "approve", leadKnock.Knock.ID, "--code", leadKnock.UserCode, "--digest", leadKnock.Knock.ApprovalDigest())
	if err == nil || !strings.Contains(err.Error(), "active agent credential") || !strings.Contains(err.Error(), "--sub lead") {
		t.Fatalf("approving active agent name as asked: %v", err)
	}
}
