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
