package engine_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/sky-valley/pagelike/internal/dom"
)

// A selector write parses the document it changes twice, once as it was
// stored and once as it is stored now, the index's own parse of the new
// document included: parsing is most of what a write to a long document
// costs, and such a write once parsed its document six times over.
func TestASelectorWriteParsesItsDocumentTwice(t *testing.T) {
	f := newFixture(t)
	const p = "/notes.html"
	var b strings.Builder
	b.WriteString(`<ul id="notes">`)
	for i := 0; i < 2000; i++ {
		fmt.Fprintf(&b, `<li id="n%d">A note of about sixty characters, like the ones people leave.</li>`, i)
	}
	b.WriteString(`</ul>`)
	f.put(p, "text/html", b.String())
	index := func() {
		t.Helper()
		if _, err := f.s.Index(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, w := range []struct{ method, rng, body string }{
		{"POST", "selector=#notes", `<li id="new">One more.</li>`},
		{"POST", "selector=#n7; placement=after", `<li id="beside">Beside the eighth.</li>`},
		{"PUT", "selector=#n9", `<li id="n9">Changed.</li>`},
		{"DELETE", "selector=#n11", ``},
		{"POST", "selector=#notes", `<li id="last">After a removal.</li>`},
	} {
		index()
		size := int64(len(f.stored(p)))
		before := dom.Tokenized()
		f.sel(w.method, p, w.rng, w.body)
		index() // as the next request does, whatever it is for
		parsed := dom.Tokenized() - before
		if after := int64(len(f.stored(p))); after > size {
			size = after
		}
		// Twice the document, and the few bytes of the request's own markup.
		if parsed > 2*size+1024 {
			t.Errorf("%s %s parsed %d bytes of a document of %d: %.1f times over, want at most 2", w.method, w.rng, parsed, size, float64(parsed)/float64(size))
		}
	}
}
