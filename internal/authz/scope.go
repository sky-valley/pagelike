package authz

import (
	"slices"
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

// GlobCovers proves containment for identical patterns, literal children,
// and literal prefixes followed by a wildcard. Other cases fail closed.
// Work on parsed tokens so escapes and alternatives cannot widen a prefix.
func GlobCovers(parent, child string) bool {
	p, c := CompileGlob(parent), CompileGlob(child)
	if parent == "" || child == "" || p.literal || c.literal {
		return false
	}
	if parent == child {
		return true
	}
	for _, seq := range c.alts {
		var literal []rune
		for _, tok := range seq {
			if tok.kind != gLit {
				break
			}
			literal = append(literal, tok.r)
		}
		if len(literal) == len(seq) && p.Match(string(literal)) {
			continue
		}
		covered := false
		for _, alt := range p.alts {
			if len(alt) == 0 || alt[len(alt)-1].kind != gAny {
				continue
			}
			n := len(alt) - 1
			if n <= len(literal) && slices.Equal(alt[:n], seq[:n]) {
				// A child may also cover a bare directory. A parent with
				// the same prefix must cover that extra match as well.
				if directoryGlob(child) && !directoryGlob(parent) && n == len(literal) {
					continue
				}
				covered = true
				break
			}
		}
		if !covered {
			return false
		}
	}
	return true
}
