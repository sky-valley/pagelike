package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/sky-valley/pagelike/internal/identity"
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
			fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\texpires=%s\troles=%s\tresources=%s\tmethods=%s\t%s\n",
				c.ID, c.Sub, c.AuthKind, c.Status, expiry, strings.Join(c.Roles, ","),
				strings.Join(c.Resources, ","), strings.Join(c.Methods, ","), c.Label)
		}
	}
	return nil
}
