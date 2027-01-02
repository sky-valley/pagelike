package authz

import (
	"strings"

	"github.com/sky-valley/pagelike/internal/identity"
)

// ScopeAllows is an additional ceiling, never a grant. The principal already
// carries only the credential's roles. Invalid globs cannot fall back to the
// literal comparison used by ordinary PageLove rules.
func ScopeAllows(sc *identity.ScopeCeiling, req *Request) bool {
	if sc == nil {
		return true
	}
	if req == nil {
		return false
	}
	if len(sc.Methods) > 0 {
		ok := false
		for _, m := range sc.Methods {
			if m == "*" || strings.EqualFold(m, req.Method) || (strings.EqualFold(m, "GET") && strings.EqualFold(req.Method, "HEAD")) {
				ok = true
				break
			}
		}
		if !ok || req.Method == "" {
			return false
		}
	}
	if len(sc.Resources) == 0 {
		return true
	}
	matched := false
	for _, pattern := range sc.Resources {
		g := CompileGlob(pattern)
		if pattern == "" || g.literal || req.Path == "" {
			return false
		}
		matched = matched || g.Match(req.Path) ||
			(!strings.HasSuffix(req.Path, "/") && directoryGlob(pattern) && g.Match(req.Path+"/"))
	}
	return matched
}

func directoryGlob(pattern string) bool {
	return strings.HasSuffix(pattern, "/*") || strings.HasSuffix(pattern, "/**")
}
