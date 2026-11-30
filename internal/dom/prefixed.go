package dom

import (
	"strings"

	"golang.org/x/net/html"
)

// IsPrefixed reports whether n is a prefixed element (<p:include>). In
// PageLove's model (BuildTree) a prefixed element always stays where it was
// written, "<p:include … />" is closed, and its content is ordinary markup,
// which is what the PageLove docs and apps rely on (pagelove-ats roles.html:
// <table><p:include … selector="#roles-body">).
func IsPrefixed(n *html.Node) bool {
	return n != nil && n.Type == html.ElementNode && n.DataAtom == 0 && strings.Contains(n.Data, ":")
}
