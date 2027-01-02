// Command pagelike runs and administers a pagelike instance.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/sky-valley/pagelike/internal/control"
	_ "github.com/sky-valley/pagelike/internal/features"
	"github.com/sky-valley/pagelike/internal/httpapi"
	"github.com/sky-valley/pagelike/internal/jsglue"
	"github.com/sky-valley/pagelike/internal/jsrt"
	"github.com/sky-valley/pagelike/internal/reactions"
	"github.com/sky-valley/pagelike/internal/report"
	"github.com/sky-valley/pagelike/internal/server"
	"github.com/sky-valley/pagelike/internal/site"
	"github.com/sky-valley/pagelike/internal/store"
)

const usage = `pagelike — a PageLove-compatible document runtime

Usage:
  pagelike serve   [--data DIR] [--listen ADDR] [--domain DOMAIN] [--trust-proxy] [--dev-insecure-auth]
                   [--outbound-allow-private] [--outbound-allow LIST] [--frame-ancestors self,https://a.example]
  pagelike host    [--data DIR] [--listen 127.0.0.1:8788] (managed hosting; see docs/hosting.md)
  pagelike site    create NAME [--default-get allow|deny] | list | delete NAME
  pagelike site    set NAME [--frame-ancestors self,https://a.example | none | any] [--image-metadata strip|keep]
  pagelike key     create [--site NAME|*] [--label TEXT] [--ttl 720h] | list | revoke ID
` + identityUsage + tokenUsage + agentUsage + `  pagelike export  --site NAME --out DIR
  pagelike import  --site NAME --in DIR [--create] [--raw]
  pagelike fork    --from SRC --to DST [--note TEXT]
  pagelike backup  --out DIR
  pagelike migrate --from-dav URL --out DIR [--key-file F] [--import --site NAME]
  pagelike events  prune --site NAME [--older-than 10m]   (drop stored stream events;
                   clients reconnecting from before then get a reset)
  pagelike version
  pagelike jsrt-worker    (internal: a server-JavaScript worker on stdin/stdout)

Common flag: --data DIR (default ./data, or $PAGELIKE_DATA).
`

func main() {
	// Server JavaScript runs in worker processes started from this binary
	// (docs/decisions/0001-server-js-engine.md); become one if asked to.
	jsrt.MaybeRunWorker()
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	if os.Args[1] == "serve" || os.Args[1] == "host" {
		if reporter, err = report.FromEnv(buildVersion()); err != nil {
			fmt.Fprintln(os.Stderr, "pagelike:", err)
			os.Exit(1)
		}
		slog.SetDefault(newLogger(slog.LevelInfo))
	}
	switch os.Args[1] {
	case "serve":
		err = cmdServe(os.Args[2:])
	case "host":
		err = cmdHost(os.Args[2:])
	case "site":
		err = cmdSite(os.Args[2:])
	case "key":
		err = cmdKey(os.Args[2:])
	case "user":
		err = cmdUser(os.Args[2:])
	case "agent", "knock":
		err = cmdAgent(os.Args[1:], os.Stdout, os.Stderr)
	case "token":
		err = cmdToken(os.Args[2:], os.Stdout, os.Stderr)
	case "identity":
		err = cmdIdentity(os.Args[2:])
	case "migrate":
		err = cmdMigrate(os.Args[2:])
	case "export", "import", "fork", "backup":
		err = cmdPortable(os.Args[1], os.Args[2:])
	case "events":
		err = cmdEvents(os.Args[2:])
	case "version", "--version", "-v":
		fmt.Println("pagelike", buildVersion())
		return
	case "-h", "--help", "help":
		fmt.Print(usage)
		return
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "pagelike:", err)
		reporter.Failure(os.Args[1], err)
		reporter.Flush()
		os.Exit(1)
	}
	reporter.Flush()
}

// reporter sends the long-running commands' own faults to Sentry when
// SENTRY_DSN is set; nil (off) otherwise. See internal/report.
var reporter *report.Reporter

// newLogger logs to stderr; its Error records also reach the reporter.
func newLogger(level slog.Level) *slog.Logger {
	return slog.New(reporter.Handler(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))
}

func defaultData() string {
	if v := os.Getenv("PAGELIKE_DATA"); v != "" {
		return v
	}
	return "./data"
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	data := fs.String("data", defaultData(), "data directory")
	listen := fs.String("listen", "127.0.0.1:8787", "listen address")
	domain := fs.String("domain", "localhost", "base domain (sites at <site>.<domain>)")
	trust := fs.Bool("trust-proxy", false, "trust X-Forwarded-Proto from a TLS-terminating proxy")
	dev := fs.Bool("dev-insecure-auth", false, "DEVELOPMENT ONLY: accept X-Pagelike-Dev-User impersonation from loopback clients")
	allowPrivate := fs.Bool("outbound-allow-private", false, "let reactions send outbound HTTP requests to private and loopback addresses")
	allowOut := fs.String("outbound-allow", "", "comma-separated private destinations reactions may reach (host, ip, host:port, CIDR)")
	jsWorkers := fs.Int("js-workers", 0, "server JavaScript worker processes (0 = one per CPU); started on first use")
	frames := fs.String("frame-ancestors", "", `default framing policy for sites without one: comma-separated "self", "none" or origins (default: frameable, as PageLove)`)
	fs.Parse(args)
	jsglue.SetWorkers(*jsWorkers)
	defer jsglue.Close()
	if err := server.CheckListen(*listen, *dev); err != nil {
		return err
	}
	var allow []string
	for _, a := range strings.Split(*allowOut, ",") {
		if a = strings.TrimSpace(a); a != "" {
			allow = append(allow, a)
		}
	}
	reactions.SetOutboundPolicy(*allowPrivate, allow)
	log := newLogger(slog.LevelInfo)
	reg, err := site.NewRegistry(*data)
	if err != nil {
		return err
	}
	defer reg.Close()
	ctl, err := control.Open(*data)
	if err != nil {
		return err
	}
	defer ctl.Close()
	srv := server.New(server.Config{Domain: *domain, TrustProxy: *trust, DevAuth: *dev, FrameAncestors: splitList(*frames)}, reg, ctl, log)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv.StartJanitor(ctx)
	hs := &http.Server{Addr: *listen, Handler: reporter.Recover(srv), ReadHeaderTimeout: 15 * time.Second}
	if *dev {
		log.Warn("DEVELOPMENT AUTH BYPASS ENABLED: X-Pagelike-Dev-User is honoured from loopback clients")
	}
	log.Info("pagelike listening", "version", buildVersion(), "addr", *listen, "sites", "<site>."+*domain, "authoring", "dav-<site>."+*domain, "data", *data)
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		hs.Shutdown(sctx)
	}()
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func openRegistry(data string) (*site.Registry, error) { return site.NewRegistry(data) }

func cmdSite(args []string) error {
	if len(args) < 1 {
		return errors.New("site: expected create|list|delete|set")
	}
	fs := flag.NewFlagSet("site", flag.ExitOnError)
	data := fs.String("data", defaultData(), "data directory")
	dg := fs.String("default-get", "allow", "default-GET mode: allow|deny")
	imageMeta := fs.String("image-metadata", "", "set: strip (default) or keep the metadata of images participants upload")
	frames := fs.String("frame-ancestors", "", `set: framing policy for every page: comma-separated "self" and origins, "none" (no framing) or "any" (no policy)`)
	sub := args[0]
	fs.Parse(reorder(args[1:]))
	reg, err := openRegistry(*data)
	if err != nil {
		return err
	}
	defer reg.Close()
	ctx := context.Background()
	switch sub {
	case "create":
		if fs.NArg() != 1 {
			return errors.New("site create NAME")
		}
		if _, err := reg.Create(ctx, fs.Arg(0), site.Settings{DefaultGet: *dg}); err != nil {
			return err
		}
		fmt.Printf("created site %s\n", fs.Arg(0))
	case "list":
		names, err := reg.List()
		if err != nil {
			return err
		}
		for _, n := range names {
			fmt.Println(n)
		}
	case "delete":
		if fs.NArg() != 1 {
			return errors.New("site delete NAME")
		}
		return reg.Delete(fs.Arg(0))
	case "set":
		if fs.NArg() != 1 || *frames == "" && *imageMeta == "" {
			return errors.New("site set NAME [--frame-ancestors LIST|none|any] [--image-metadata strip|keep]")
		}
		if *imageMeta != "" && *imageMeta != "strip" && *imageMeta != "keep" {
			return errors.New("site set: --image-metadata must be strip or keep")
		}
		var list []string
		if *frames != "any" && *frames != "" {
			list = splitList(*frames)
			if httpapi.FramePolicy(list, nil) == "frame-ancestors 'none'" && *frames != "none" {
				return fmt.Errorf("site set: --frame-ancestors %q names no valid source (self, none or http(s) origins)", *frames)
			}
		}
		st, err := reg.Get(ctx, fs.Arg(0))
		if err != nil {
			return err
		}
		return st.UpdateSettings(ctx, func(s *site.Settings) {
			if *frames != "" {
				s.FrameAncestors = list
			}
			switch *imageMeta {
			case "strip":
				s.ImageMetadata = ""
			case "keep":
				s.ImageMetadata = "keep"
			}
		})
	default:
		return fmt.Errorf("site: unknown subcommand %q", sub)
	}
	return nil
}

func cmdKey(args []string) error {
	if len(args) < 1 {
		return errors.New("key: expected create|list|revoke")
	}
	fs := flag.NewFlagSet("key", flag.ExitOnError)
	data := fs.String("data", defaultData(), "data directory")
	siteName := fs.String("site", "*", "site the key may author (* = all, instance admin)")
	label := fs.String("label", "", "label")
	ttl := fs.Duration("ttl", 0, "lifetime (0 = no expiry)")
	sub := args[0]
	fs.Parse(reorder(args[1:]))
	if err := os.MkdirAll(*data, 0o750); err != nil {
		return err
	}
	ctl, err := control.Open(*data)
	if err != nil {
		return err
	}
	defer ctl.Close()
	ctx := context.Background()
	switch sub {
	case "create":
		secret, k, err := ctl.CreateKey(ctx, *label, strings.Split(*siteName, ","), *ttl)
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "created key %s (prefix %s) for sites %s — shown once:\n", k.ID, k.Prefix, *siteName)
		fmt.Println(secret)
	case "list":
		keys, err := ctl.List(ctx)
		if err != nil {
			return err
		}
		for _, k := range keys {
			exp := "never"
			if k.ExpiresMS != 0 {
				exp = time.UnixMilli(k.ExpiresMS).UTC().Format(time.RFC3339)
			}
			fmt.Printf("%s\t%s…\t%s\t%s\texpires %s\n", k.ID, k.Prefix, strings.Join(k.Sites, ","), k.Label, exp)
		}
	case "revoke":
		if fs.NArg() != 1 {
			return errors.New("key revoke ID")
		}
		ok, err := ctl.Revoke(ctx, fs.Arg(0))
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("no such key")
		}
	default:
		return fmt.Errorf("key: unknown subcommand %q", sub)
	}
	return nil
}

// reorder moves flags before positional arguments so "site create foo --x"
// works with the standard flag package.
func reorder(args []string) []string {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			flags = append(flags, a)
			if !strings.Contains(a, "=") && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") && !isBoolFlag(a) {
				flags = append(flags, args[i+1])
				i++
			}
			continue
		}
		pos = append(pos, a)
	}
	return append(flags, pos...)
}

func isBoolFlag(a string) bool {
	switch strings.TrimLeft(a, "-") {
	case "verified", "password-stdin", "create", "raw", "trust-proxy", "dev-insecure-auth", "authored-from-live", "clear", "client-secret-stdin", "import", "cascade", "allow-bearer-knock", "force", "body-stdin":
		return true
	}
	return false
}

func cmdPortable(cmd string, args []string) error {
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	data := fs.String("data", defaultData(), "data directory")
	siteName := fs.String("site", "", "site")
	out := fs.String("out", "", "output directory")
	in := fs.String("in", "", "input directory")
	state := fs.String("state", "live", "export: live (current documents + authored baseline) or authored")
	create := fs.Bool("create", false, "import: create the site")
	raw := fs.Bool("raw", false, "import: load a plain directory of files without pagelike-export.json")
	authoredFromLive := fs.Bool("authored-from-live", false, "import: treat imported documents as the authored baseline")
	from := fs.String("from", "", "fork: source site")
	to := fs.String("to", "", "fork: new site")
	note := fs.String("note", "", "fork: note recorded in lineage")
	fs.Parse(reorder(args))
	reg, err := openRegistry(*data)
	if err != nil {
		return err
	}
	defer reg.Close()
	ctx := context.Background()
	switch cmd {
	case "export":
		st, err := reg.Get(ctx, *siteName)
		if err != nil || *out == "" {
			return fmt.Errorf("export --site NAME --out DIR (%v)", err)
		}
		m, err := site.Export(ctx, st, *out, *state)
		if err != nil {
			return err
		}
		fmt.Printf("exported %d documents (%s state, version %s) to %s\n", len(m.Documents), m.State, m.Version, *out)
	case "import":
		if *in == "" || *siteName == "" {
			return errors.New("import --site NAME --in DIR [--create] [--raw]")
		}
		var st *site.Site
		if *create {
			st, err = reg.Create(ctx, *siteName, site.Settings{})
		} else {
			st, err = reg.Get(ctx, *siteName)
		}
		if err != nil {
			return err
		}
		var m *site.Manifest
		if *raw {
			m, err = site.ImportRaw(ctx, st, *in)
		} else {
			m, err = site.Import(ctx, st, *in, site.ImportOptions{AuthoredFromLive: *authoredFromLive})
		}
		if err != nil {
			if *create {
				reg.Delete(*siteName)
			}
			return err
		}
		if len(m.NotExported) > 0 {
			fmt.Printf("imported %d documents into %s; not imported: %s\n", len(m.Documents), *siteName, strings.Join(m.NotExported, "; "))
		} else {
			fmt.Printf("imported %d documents into %s\n", len(m.Documents), *siteName)
		}
	case "fork":
		if *from == "" || *to == "" {
			return errors.New("fork --from SRC --to DST")
		}
		st, err := site.Fork(ctx, reg, *from, *to, *note)
		if err != nil {
			return err
		}
		l := st.Settings().Lineage
		fmt.Printf("forked %s → %s (source version %s); participant state, identities and keys were not copied\n", *from, *to, l.SourceDigest)
	case "backup":
		if *out == "" {
			return errors.New("backup --out DIR")
		}
		return backup(ctx, reg, *data, *out)
	}
	return nil
}

// backup writes a consistent copy of every site (its database and the
// blobs that copy names) and of the control database. It only reads the
// data directory, so the host keeps serving while it runs: stopping the
// host for a backup refuses every request in the meantime. Each database
// is copied in one read transaction, so a site is consistent in itself;
// sites are independent of each other. Restore by stopping pagelike and
// copying the backup directory over the data directory.
func backup(ctx context.Context, reg *site.Registry, data, out string) error {
	names, err := reg.List()
	if err != nil {
		return err
	}
	if err := backupSites(ctx, reg, data, out, names); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(data, "control.db")); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return store.VacuumInto(ctx, filepath.Join(data, "control.db"), filepath.Join(out, "control.db"))
}

// backupSites copies the sites named, which were there a moment ago: the
// host may have deleted one since (a temporary site at its hour's end), or
// delete it while it is copied. Such a site is not in the backup.
func backupSites(ctx context.Context, reg *site.Registry, data, out string, names []string) error {
	if err := os.MkdirAll(filepath.Join(out, "sites"), 0o750); err != nil {
		return err
	}
	for _, n := range names {
		missing, err := store.Snapshot(ctx, filepath.Join(data, "sites", n), filepath.Join(out, "sites", n))
		if !reg.Exists(n) {
			if err := os.RemoveAll(filepath.Join(out, "sites", n)); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("backup %s: %w", n, err)
		}
		// The copy is as faithful as the site: a document whose upload is
		// not on disk is not readable in the site either.
		for _, sha := range missing {
			fmt.Fprintf(os.Stderr, "pagelike: backup %s: blob %s is named by a document and not on disk\n", n, sha)
		}
		fmt.Printf("backed up site %s\n", n)
	}
	return nil
}

// cmdEvents maintains a site's stored stream events. The server prunes
// events older than the retention window whenever a client reconnects;
// "prune" does the same on demand, with any age (0 drops them all).
func cmdEvents(args []string) error {
	if len(args) < 1 || args[0] != "prune" {
		return errors.New("events: expected prune --site NAME [--older-than DURATION]")
	}
	fs := flag.NewFlagSet("events", flag.ExitOnError)
	data := fs.String("data", defaultData(), "data directory")
	siteName := fs.String("site", "", "site")
	older := fs.Duration("older-than", 10*time.Minute, "drop events older than this (0 = all)")
	fs.Parse(reorder(args[1:]))
	if *siteName == "" {
		return errors.New("events prune: --site is required")
	}
	reg, err := openRegistry(*data)
	if err != nil {
		return err
	}
	defer reg.Close()
	ctx := context.Background()
	s, err := reg.Get(ctx, *siteName)
	if err != nil {
		return err
	}
	// An age of 0 must include events stamped in the current millisecond.
	n, err := s.Store.PruneEvents(ctx, time.Now().Add(-*older).Add(time.Millisecond))
	if err != nil {
		return err
	}
	fmt.Printf("pruned %d events from %s\n", n, *siteName)
	return nil
}

// version is set at release build time (-ldflags "-X main.version=v1.2.3").
var version = ""

// buildVersion reports the release version, or the module version for
// `go install …@version` builds, or "dev".
func buildVersion() string {
	if version != "" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return "dev"
}

// splitList splits a comma-separated flag value, dropping empty items.
func splitList(v string) []string {
	var out []string
	for _, a := range strings.Split(v, ",") {
		if a = strings.TrimSpace(a); a != "" {
			out = append(out, a)
		}
	}
	return out
}
