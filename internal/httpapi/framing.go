package httpapi

import (
	"net/url"
	"strings"
)

// FramePolicy is the Content-Security-Policy value a site's framing policy
// sends on every public-plane response (pagelike extension, issue #4): the
// site's sources, else the instance's, else none, which leaves pages
// frameable as on PageLove. Sources are "none", "self" or http(s) origins;
// anything else is ignored, and a list that names nothing valid sends
// frame-ancestors 'none' rather than no policy.
func FramePolicy(site, instance []string) string {
	sources := site
	if len(sources) == 0 {
		sources = instance
	}
	if len(sources) == 0 {
		return ""
	}
	var out []string
	none := false
	for _, s := range sources {
		switch s = strings.TrimSpace(s); strings.ToLower(s) {
		case "none", "'none'":
			none = true
		case "self", "'self'":
			out = append(out, "'self'")
		default:
			if o, ok := frameOrigin(s); ok {
				out = append(out, o)
			}
		}
	}
	if none || len(out) == 0 {
		return "frame-ancestors 'none'"
	}
	return "frame-ancestors " + strings.Join(out, " ")
}

// frameOrigin accepts scheme://host[:port] with an http(s) scheme.
func frameOrigin(s string) (string, bool) {
	if strings.ContainsAny(s, " ;,'\"") {
		return "", false
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", false
	}
	return u.Scheme + "://" + u.Host, true
}
