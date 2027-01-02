package main

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/sky-valley/pagelike/internal/authz"
	"github.com/sky-valley/pagelike/internal/identity"
	"github.com/sky-valley/pagelike/internal/site"
)

const tokenUsage = `  pagelike token    create --site NAME --sub SUB [--roles a,b] [--resources /a/*,/b] [--methods GET,PUT]
                    [--sponsor S] [--max-depth N] [--max-children N] [--max-invites-hour N] [--label TEXT] [--ttl 24h]
  pagelike token    list --site NAME | revoke --site NAME CRED_ID [--cascade]
`

func cmdToken(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("token: expected create|list|revoke")
	}
	fs := flag.NewFlagSet("token", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	data := fs.String("data", defaultData(), "data directory")
	name := fs.String("site", "", "site")
	var opts identity.CredentialOptions
	var roles, resources, methods string
	var cascade bool
	switch args[0] {
	case "create":
		fs.StringVar(&opts.Sub, "sub", "", "agent subject")
		fs.StringVar(&roles, "roles", "", "comma-separated roles")
		fs.StringVar(&resources, "resources", "", "comma-separated resource globs")
		fs.StringVar(&methods, "methods", "", "comma-separated methods")
		fs.StringVar(&opts.Sponsor, "sponsor", "", "sponsor")
		fs.IntVar(&opts.DepthRemaining, "max-depth", 0, "delegation depth")
		fs.IntVar(&opts.MaxActiveChildren, "max-children", 0, "active child limit")
		fs.IntVar(&opts.MaxInvitesHour, "max-invites-hour", 0, "hourly invite limit")
		fs.StringVar(&opts.Label, "label", "", "display label")
		fs.DurationVar(&opts.TTL, "ttl", 24*time.Hour, "credential lifetime (0 disables expiry)")
	case "revoke":
		fs.BoolVar(&cascade, "cascade", false, "also revoke descendants")
	case "list":
	default:
		return errors.New("token: expected create|list|revoke")
	}
	if err := fs.Parse(reorder(args[1:])); err != nil {
		return errors.New(tokenUsage)
	}
	if *name == "" || (args[0] == "revoke" && fs.NArg() != 1) || (args[0] != "revoke" && fs.NArg() != 0) {
		return errors.New(tokenUsage)
	}
	ctx := context.Background()
	reg, st, err := openSite(ctx, *data, *name)
	if err != nil {
		return err
	}
	defer reg.Close()
	switch args[0] {
	case "create":
		opts.Roles, opts.Resources, opts.Methods = identity.SplitRoles(roles), splitList(resources), splitList(methods)
		if (resources != "" && len(opts.Resources) == 0) || (methods != "" && len(opts.Methods) == 0) {
			return errors.New("token: empty scope list")
		}
		secret, c, err := st.Users.CreateBearerCredential(ctx, opts)
		if err != nil {
			return err
		}
		if opts.TTL == 0 {
			fmt.Fprintln(stderr, "warning: this credential never expires")
		}
		fmt.Fprintf(stderr, "Created credential %s for %s (ttl %s). Save the token now. It is shown only once.\n", c.ID, c.Sub, opts.TTL)
		_, err = fmt.Fprintln(stdout, secret)
		return err
	case "revoke":
		return st.Users.RevokeCredential(ctx, fs.Arg(0), cascade)
	default:
		cs, err := st.Users.ListCredentials(ctx)
		if err != nil {
			return err
		}
		for _, c := range cs {
			expiry := "never"
			if c.ExpiresMS != 0 {
				expiry = time.UnixMilli(c.ExpiresMS).UTC().Format(time.RFC3339)
			}
			fmt.Fprintf(stdout, "%s\t%s\tauth_kind=%s\t%s\tkey_id=%s\texpires=%s\troles=%s\tresources=%s\tmethods=%s\t%s\n",
				c.ID, c.Sub, c.AuthKind, c.Status, c.KeyID, expiry, strings.Join(c.Roles, ","),
				strings.Join(c.Resources, ","), strings.Join(c.Methods, ","), c.Label)
		}
	}
	return nil
}

const agentUsage = `  pagelike agent    config --site NAME [--knock-mode closed|invite-only|open] [--max-pending N]
                    [--knock-ttl DUR] [--default-worker-ttl DUR] [--max-child-ttl DUR] [--allow-bearer-knock=true|false]
  pagelike agent    keygen [--out KEY_FILE] [--force]
  pagelike agent    sign --key KEY_FILE --method METHOD --url URL [--body-file F | --body-stdin]
                    [--header "K: V"]... [--sign-header name]... [--format headers|curl|json]
  pagelike knock    list --site NAME | deny --site NAME KNOCK_ID
  pagelike knock    approve --site NAME KNOCK_ID --code XXXX-XXXX --digest sha256:...
                    [--sub SUB] [--roles a,b] [--resources /work/*] [--methods GET,PUT] [--ttl 4h]
`

func cmdAgent(args []string, stdout, stderr io.Writer) error {
	if len(args) < 2 {
		return errors.New(agentUsage)
	}
	action := args[0] + " " + args[1]
	fs := flag.NewFlagSet(action, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	switch action {
	case "agent keygen":
		return agentKeygen(fs, args[2:], stdout, stderr)
	case "agent sign":
		return agentSign(fs, args[2:], os.Stdin, stdout)
	}
	data := fs.String("data", defaultData(), "data directory")
	name := fs.String("site", "", "site")
	var opts site.AgentAuthSettings
	var grant identity.CredentialOptions
	var code, digest, roles, methods, resources string
	count := 0
	switch action {
	case "agent config":
		fs.StringVar(&opts.KnockMode, "knock-mode", "", "knock mode")
		fs.IntVar(&opts.MaxPending, "max-pending", 0, "pending limit")
		fs.StringVar(&opts.KnockTTL, "knock-ttl", "", "pairing lifetime")
		fs.StringVar(&opts.DefaultWorkerTTL, "default-worker-ttl", "", "worker lifetime")
		fs.StringVar(&opts.MaxChildTTL, "max-child-ttl", "", "maximum delegated lifetime")
		fs.BoolVar(&opts.AllowBearerKnock, "allow-bearer-knock", false, "enable bearer pairing")
	case "knock approve":
		count = 1
		fs.StringVar(&code, "code", "", "pairing code supplied by the requester")
		fs.StringVar(&digest, "digest", "", "approval digest from the reviewed knock")
		fs.StringVar(&grant.Sub, "sub", "", "approved subject")
		fs.StringVar(&roles, "roles", "", "roles")
		fs.StringVar(&methods, "methods", "", "methods")
		fs.StringVar(&resources, "resources", "", "resource globs")
		fs.DurationVar(&grant.TTL, "ttl", 4*time.Hour, "worker lifetime")
	case "knock deny":
		count = 1
	case "knock list":
	default:
		return errors.New(agentUsage)
	}
	if fs.Parse(reorder(args[2:])) != nil || *name == "" || fs.NArg() != count {
		return errors.New(agentUsage)
	}
	flags := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { flags[f.Name] = true })
	ctx := context.Background()
	reg, st, err := openSite(ctx, *data, *name)
	if err != nil {
		return err
	}
	defer reg.Close()
	a := st.Settings().AgentAuth
	switch action {
	case "agent config":
		if flags["knock-mode"] {
			a.KnockMode = opts.KnockMode
		}
		if flags["max-pending"] {
			a.MaxPending = opts.MaxPending
		}
		if flags["knock-ttl"] {
			a.KnockTTL = opts.KnockTTL
		}
		if flags["default-worker-ttl"] {
			a.DefaultWorkerTTL = opts.DefaultWorkerTTL
		}
		if flags["max-child-ttl"] {
			a.MaxChildTTL = opts.MaxChildTTL
		}
		if flags["allow-bearer-knock"] {
			a.AllowBearerKnock = opts.AllowBearerKnock
		}
		if _, err := a.Admission(); err != nil {
			return err
		}
		if opts.KnockMode == "open" {
			fmt.Fprintln(stderr, "warning: open knock mode lets anyone request access. Verify each pairing code and requested grant.")
		}
		if err := st.UpdateSettings(ctx, func(s *site.Settings) { s.AgentAuth = a }); err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(a)
	case "knock list":
		knocks, err := st.Users.ListKnocks(ctx)
		if err != nil {
			return err
		}
		for _, k := range knocks {
			g := k.Grant
			fmt.Fprintf(stdout, "%s\t%s\tsub=%s\tsub_is_account=%t\tsub_is_agent=%t\tunrestricted=%t\tauth_kind=%s\tkey_id=%s\tdigest=%s\texpires=%s\tuntrusted label=%q purpose=%q roles=%q resources=%q methods=%q\n", k.ID, k.Status, g.Sub, k.AccountName, k.AgentName, g.Unrestricted(), k.AuthKind, k.KeyID, k.ApprovalDigest(),
				time.UnixMilli(k.ExpiresMS).UTC().Format(time.RFC3339), g.Label, k.Message, g.Roles, g.Resources, g.Methods)
			if k.Status != "pending" {
				continue
			}
			if k.AccountName {
				fmt.Fprintf(stderr, "warning: %s asks for the name of an existing account, %s. Its holder would be that person to every rule that names them. Approve it under another --sub, or say --sub %s yourself to allow it.\n", k.ID, g.Sub, g.Sub)
			}
			if k.AgentName {
				fmt.Fprintf(stderr, "warning: %s asks for the name of an active agent credential, %s. Its holder would match every rule that names it. Approve it under another --sub, or say --sub %s yourself to allow it.\n", k.ID, g.Sub, g.Sub)
			}
			if g.Unrestricted() {
				fmt.Fprintf(stderr, "warning: %s asks for no limit: everything this site's rules give its name. Narrow it with --roles, --resources or --methods.\n", k.ID)
			}
		}
		return nil
	}
	k, err := st.Users.GetKnock(ctx, fs.Arg(0))
	if err != nil {
		return err
	}
	by := identity.Approver{Sub: "cli"}
	if action == "knock deny" {
		_, err = st.Users.DenyKnock(ctx, k.ID, k.Version, by)
		return err
	}
	if code == "" {
		return errors.New("knock approve requires --code from the requester")
	}
	if digest == "" {
		return errors.New("knock approve requires --digest sha256:... from knock list")
	}
	if flags["sub"] && identity.ValidateSub(grant.Sub) != nil {
		return identity.ErrInvalidSub
	}
	if flags["roles"] {
		grant.Roles = append([]string{}, identity.SplitRoles(roles)...)
	}
	if flags["methods"] {
		grant.Methods = append([]string{}, splitList(methods)...)
	}
	if flags["resources"] {
		grant.Resources = append([]string{}, splitList(resources)...)
	}
	if !flags["ttl"] {
		grant.TTL = 0
	} else if grant.TTL < time.Millisecond {
		return identity.ErrGrant
	}
	policy, err := a.Admission()
	if err != nil {
		return err
	}
	policy.GlobCovers = authz.GlobCovers
	_, err = st.Users.ApproveKnock(ctx, k.ID, k.Version, code, digest, by, policy, grant)
	if errors.Is(err, identity.ErrSubTaken) {
		switch {
		case k.AccountName && !k.AgentName:
			return fmt.Errorf("%s is an existing account's name on this site, and the requester would be that person to every rule that names them; approve under another --sub, or pass --sub %s yourself to allow it", k.Grant.Sub, k.Grant.Sub)
		case !k.AccountName && k.AgentName:
			return fmt.Errorf("%s is the name of an active agent credential on this site, and the requester would match every rule that names it; approve under another --sub, or pass --sub %s yourself to allow it", k.Grant.Sub, k.Grant.Sub)
		default:
			return fmt.Errorf("%s is held by an existing account or active agent credential on this site, and the requester would match every rule that names it; approve under another --sub, or pass --sub %s yourself to allow it", k.Grant.Sub, k.Grant.Sub)
		}
	}
	if err == nil && k.KeyID != "" {
		fmt.Fprintf(stdout, "approved %s auth_kind=%s key_id=%s\n", k.ID, k.AuthKind, k.KeyID)
	}
	return err
}

func agentKeygen(fs *flag.FlagSet, args []string, stdout, stderr io.Writer) error {
	path := fs.String("out", "agent.pem", "PKCS#8 private key file")
	force := fs.Bool("force", false, "replace an existing file")
	if fs.Parse(reorder(args)) != nil || fs.NArg() != 0 || *path == "" {
		return errors.New(agentUsage)
	}
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		return err
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return err
	}
	// Publish a complete 0600 file. Never follow an existing symlink or
	// truncate a previously world-readable file in place, even with --force.
	f, err := os.CreateTemp(filepath.Dir(*path), ".agent-key-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = pem.Encode(f, &pem.Block{Type: "PRIVATE KEY", Bytes: der})
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if *force {
		err = os.Rename(f.Name(), *path)
	} else {
		err = os.Link(f.Name(), *path)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "Wrote Ed25519 private key to %s\n", *path)
	return json.NewEncoder(stdout).Encode(identity.Ed25519Key(pub))
}

func readAgentKey(path string) (ed25519.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, rest := pem.Decode(data)
	invalid := errors.New("expected a single PKCS#8 Ed25519 private key")
	if block == nil || block.Type != "PRIVATE KEY" || len(rest) != 0 {
		return nil, invalid
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	priv, ok := key.(ed25519.PrivateKey)
	if err != nil || !ok {
		return nil, invalid
	}
	return priv, nil
}

func agentSign(fs *flag.FlagSet, args []string, stdin io.Reader, stdout io.Writer) error {
	key := fs.String("key", "", "PKCS#8 private key file")
	method := fs.String("method", "", "HTTP method")
	target := fs.String("url", "", "absolute request URL")
	file := fs.String("body-file", "", "request body")
	pipe := fs.Bool("body-stdin", false, "read body from stdin")
	format := fs.String("format", "headers", "headers, curl or json")
	var headers, covered []string
	fs.Func("header", "request header", func(s string) error { headers = append(headers, s); return nil })
	fs.Func("sign-header", "additional covered field", func(s string) error { covered = append(covered, s); return nil })
	if fs.Parse(reorder(args)) != nil || fs.NArg() != 0 || *method == "" || *key == "" || *target == "" || *pipe && *file != "" || (*format != "headers" && *format != "curl" && *format != "json") {
		return errors.New(agentUsage)
	}
	req, err := http.NewRequest(strings.ToUpper(*method), *target, nil)
	if err != nil || req.Host == "" || req.URL.User != nil || req.URL.Fragment != "" {
		return errors.New("expected an absolute HTTP(S) request URL and method")
	}
	for _, line := range headers {
		k, v, ok := strings.Cut(line, ":")
		k = http.CanonicalHeaderKey(k)
		if !ok || strings.ContainsAny(line, "\r\n\x00") || k == "Host" || k == "Signature" || k == "Signature-Input" {
			return errors.New("invalid or reserved request header")
		}
		req.Header.Add(k, strings.Trim(v, " \t"))
	}
	priv, err := readAgentKey(*key)
	if err != nil {
		return err
	}
	var body []byte
	if *pipe {
		body, err = io.ReadAll(stdin)
	} else if *file != "" {
		body, err = os.ReadFile(*file)
	}
	if err != nil {
		return err
	}
	if err := identity.SignRequest(req, priv, body, time.Now(), covered...); err != nil {
		return errors.New("cannot sign request, check URL and covered headers")
	}
	fields := map[string]string{}
	for name, values := range req.Header {
		fields[name] = strings.Join(values, ", ")
	}
	if *format == "json" {
		return json.NewEncoder(stdout).Encode(fields)
	}
	var lines []string
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		line := name + ": " + fields[name]
		if *format == "curl" {
			line = "-H '" + strings.ReplaceAll(line, "'", "'\\''") + "'"
		}
		lines = append(lines, line)
	}
	sep := "\n"
	if *format == "curl" {
		sep = " "
	}
	_, err = fmt.Fprintln(stdout, strings.Join(lines, sep))
	return err
}
