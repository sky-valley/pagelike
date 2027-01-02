package authz

import (
	"testing"

	"github.com/sky-valley/pagelike/internal/identity"
)

func TestScopeAllows(t *testing.T) {
	for _, tc := range []struct {
		method, path       string
		methods, resources []string
		want               bool
	}{
		{"GET", "/a", nil, nil, true},
		{"head", "/a/b", []string{"gEt"}, []string{"/x", "/a/*"}, true},
		{"GET", "/a", []string{"HEAD"}, nil, false},
		{"MOVE", "/a", []string{"*"}, []string{"/{a,b}"}, true},
		{"PUT", "/ab", []string{"PUT"}, []string{"/a/*"}, false},
		{"GET", "/a", nil, []string{"/a/*"}, true},
		{"GET", "/work", nil, []string{"/work/*"}, true},
		{"GET", "/work", nil, []string{"/work/**"}, true},
		{"GET", "/[", nil, []string{"/["}, false},
		{"GET", "/a", nil, []string{"", "*"}, false},
		{"GET", "", nil, []string{"*"}, false},
	} {
		if got := ScopeAllows(&identity.ScopeCeiling{Methods: tc.methods, Resources: tc.resources}, &Request{Method: tc.method, Path: tc.path}); got != tc.want {
			t.Errorf("%+v: got %t", tc, got)
		}
	}
}

func TestDecideExplicit(t *testing.T) {
	req := Request{Principal: &identity.Principal{Authenticated: true, Sub: "owner", Roles: []string{"admins"}}, Path: "/control", Method: "GET"}
	if policyOf(t, true).DecideExplicit(req, nil) {
		t.Fatal("default GET granted management")
	}
	for actor, want := range map[string]bool{"*": false, "other": false, "owner": true, "users": true, "role:admins": true} {
		pol := policyOf(t, true, rule(actor, "/control", "GET", "", "allow"))
		if pol.DecideExplicit(req, nil) != want {
			t.Errorf("actor %s", actor)
		}
	}
	pol := policyOf(t, true, rule("owner", "/*", "GET", "", "allow"), rule("owner", "/control", "GET", "", "deny"))
	if pol.DecideExplicit(req, nil) {
		t.Fatal("explicit deny ignored")
	}
}

func TestDecideScoped(t *testing.T) {
	const prefix = "/-pagelike/"
	const agent = prefix + "agent/*"
	req := Request{Principal: &identity.Principal{Authenticated: true, Sub: "operator"}}
	for _, endpoint := range []string{"knocks", "invites", "credentials"} {
		req.Path, req.Method = prefix+"agent/"+endpoint, "GET"
		if endpoint == "invites" {
			req.Method = "POST"
		}
		for _, tc := range []struct {
			actor, resource string
			want            bool
		}{
			{"users", "/*", false}, {"authenticated", "/**", false}, {"operator", "*", false},
			{"*", agent, false}, {"operator", agent, true}, {"users", agent, true}, {"authenticated", agent, true},
		} {
			p := policyOf(t, true, rule(tc.actor, tc.resource, "*", "", "allow"))
			if got := p.DecideScoped(req, prefix); got != tc.want {
				t.Errorf("%s actor %s resource %s: got %t", req.Path, tc.actor, tc.resource, got)
			}
		}
	}
	p := policyOf(t, false, rule("users", agent, "*", "", "allow"), rule("operator", "/*", "*", "", "allow"))
	if p.DecideScoped(req, prefix) {
		t.Fatal("losing scoped rule granted access")
	}
	p.Rules[1].Resources = append(p.Rules[1].Resources, prefix+"other/*")
	if p.DecideScoped(req, prefix) {
		t.Fatal("nonmatching scoped resource granted access")
	}
}

func TestScopeIntersectsPolicy(t *testing.T) {
	pol := policyOf(t, true, rule("*", "/a", "*", "", "allow"), rule("*", "/a", "POST", "", "deny"), rule("*", "/b", "*", "p", "allow"))
	pr := &identity.Principal{Authenticated: true, Sub: "worker", Scope: &identity.ScopeCeiling{Resources: []string{"/a"}, Methods: []string{"GET", "POST", "OPTIONS"}}}
	for _, m := range []string{"GET", "HEAD", "PUT", "POST", "DELETE", "MOVE", "OPTIONS"} {
		req := Request{Principal: pr, Method: m, Path: "/a"}
		want := m == "GET" || m == "HEAD" || m == "OPTIONS"
		if pol.Decide(req, nil).Allowed != want || pol.DecideText(req, "p").Allowed != want {
			t.Errorf("%s: want %t", m, want)
		}
		req.Path = "/b"
		if pol.Decide(req, nil).Allowed || pol.DecideText(req, "p").Allowed {
			t.Errorf("%s escaped path scope", m)
		}
	}
	req := Request{Principal: pr, Path: "/a", Method: "GET", Subscribe: true}
	if !pol.Decide(req, nil).Allowed {
		t.Fatal("allowed stream denied")
	}
	pr.Scope.Methods = []string{"PUT"}
	if pol.Decide(req, nil).Allowed {
		t.Fatal("stream escaped method scope")
	}
}

func TestGlobCovers(t *testing.T) {
	for _, tc := range []struct {
		parent, child string
		want          bool
	}{
		{"/work/*", "/work/a.html", true}, {"/work/*", "/work/**", true}, {"/work/*", "/work-extra/*", false},
		{"/*", "/work/*", true}, {"/work/*", "/system/*", false}, {"/work/*", "/work/[", false},
		{"*", "/a/*", true}, {"/a/*", "/a/b/*", true}, {"/a/*", "/a/*", true},
		{"/a/*", "/ab/*", false}, {"/a/*", "/a", false}, {"/a/*", "/a/{x,y}/*", true},
		{"/a/*", "/{a,b}/*", false}, {"/a/?", "/a/*", false}, {"/a/[ab]", "/a/b", true},
		{"/a/\\*", "/a/*", false}, {"/a/*", "/a\\/*", true}, {"/[", "/[", false}, {"*", "", false}, {"", "", false},
	} {
		if GlobCovers(tc.parent, tc.child) != tc.want {
			t.Errorf("GlobCovers(%q,%q) want %t", tc.parent, tc.child, tc.want)
		}
	}
}
