package schema

import (
	"golang.org/x/net/html"

	"github.com/sky-valley/pagelike/internal/dom"
)

// srcDoc is a parsed markup document that a write or cascade mutates. Its
// stored bytes are the storage serialization of the tree: PageLove stores
// every HTML write serialized (LO-15), and XML documents changed here are
// re-serialized too.
type srcDoc struct {
	path    string
	ct      string
	root    *html.Node
	changed bool
}

func newSrcDoc(path, ct string, root *html.Node) *srcDoc {
	return &srcDoc{path: path, ct: ct, root: root}
}

// replace puts nodes in place of orig.
func (d *srcDoc) replace(orig *html.Node, nodes []*html.Node) {
	d.changed = true
	parent := orig.Parent
	if parent == nil {
		return
	}
	for _, n := range nodes {
		if n.Parent != nil {
			n.Parent.RemoveChild(n)
		}
		parent.InsertBefore(n, orig)
	}
	parent.RemoveChild(orig)
}

// remove deletes n.
func (d *srcDoc) remove(n *html.Node) { d.replace(n, nil) }

// appendChild adds n as the last child of parent.
func (d *srcDoc) appendChild(parent, n *html.Node) {
	d.changed = true
	parent.AppendChild(n)
}

// bytes returns the document's new stored form.
func (d *srcDoc) bytes() []byte { return dom.RenderStorage(d.root) }
