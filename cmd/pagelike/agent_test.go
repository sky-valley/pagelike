package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	dir := t.TempDir()
	if err := cmdPortable("export", []string{"--data", data, "--site", "source", "--out", dir}); err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile(filepath.Join(dir, "pagelike-export.json"))
	if err != nil {
		t.Fatal(err)
	}
	secretFree(string(manifest))
	for _, bad := range []string{c.ID, c.Prefix, c.Label, c.Sub, "agent_auth", "knock_mode"} {
		if strings.Contains(string(manifest), bad) {
			t.Fatal("credential metadata leaked in export")
		}
	}
	dst, err := reg.Create(ctx, "dest", site.Settings{})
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
