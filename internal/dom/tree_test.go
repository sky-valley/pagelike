package dom_test

import (
	"strings"
	"testing"

	"github.com/sky-valley/pagelike/internal/dom"
	"github.com/sky-valley/pagelike/internal/htmlser"
	"golang.org/x/net/html"
)

// TestStoredFormMatchesLive parses each probe body with PageLove's model and
// serializes it in PageLove's form; the result must equal what live
// PageLove stored and echoed (LO-15), and be a fixed point.
func TestStoredFormMatchesLive(t *testing.T) {
	for _, c := range liveStoredForms {
		doc, _ := dom.BuildTree(c.src)
		got := htmlser.String(doc, htmlser.Options{PageLove: true})
		want := c.stored
		if fix, ok := attrLtGt[c.name]; ok {
			// The one deliberate difference: < and > are escaped in
			// attribute values (htmlser.Options.PageLove).
			want = strings.ReplaceAll(want, fix[0], fix[1])
		}
		if got != want {
			t.Errorf("%s:\n src   %q\n got   %q\n want  %q", c.name, c.src, got, want)
			continue
		}
		again, _ := dom.BuildTree(got)
		if s := htmlser.String(again, htmlser.Options{PageLove: true}); s != got {
			t.Errorf("%s: not a fixed point: %q -> %q", c.name, got, s)
		}
	}
}

// attrLtGt maps the live stored forms whose attribute values hold < or > to
// the replacement pagelike's escaping makes.
var attrLtGt = map[string][2]string{
	"attributes":       {`title="<&amp;>"`, `title="&lt;&amp;&gt;"`},
	"put attr-escapes": {"title=\"a\u00a0b<c>d&amp;e\"", "title=\"a\u00a0b&lt;c&gt;d&amp;e\""},
}

// TestNoscriptAttributeCannotBreakOut: a stored noscript whose content
// carries "</noscript>" in an attribute value does not become live markup
// when a browser parses it as raw text.
func TestNoscriptAttributeCannotBreakOut(t *testing.T) {
	doc, _ := dom.BuildTree(`<noscript><img alt="</noscript><img src=x onerror=alert(1)>"></noscript>`)
	got := htmlser.String(doc, htmlser.Options{PageLove: true})
	if strings.Contains(got, "</noscript><img") {
		t.Fatalf("stored form lets the attribute close noscript: %q", got)
	}
}

// TestMarkupInIframeNoembedNoframesPlaintext: live PageLove builds elements
// inside iframe, noembed, noframes and plaintext (a selector "iframe b"
// matched, and plaintext ended at its end tag), unlike HTML5's tokenizer
// (live 2026-11-29, LO-16).
func TestMarkupInIframeNoembedNoframesPlaintext(t *testing.T) {
	for _, name := range []string{"iframe", "noembed", "noframes", "plaintext"} {
		doc, _ := dom.BuildTree("<div><" + name + "><b>x</b>&amp;</" + name + "><p>after</p></div>")
		div := doc.FirstChild
		el := div.FirstChild
		if el == nil || el.Data != name {
			t.Fatalf("%s: first child %+v", name, el)
		}
		if b := el.FirstChild; b == nil || b.Type != html.ElementNode || b.Data != "b" {
			t.Errorf("%s: content is not markup: %+v", name, b)
		}
		if b := el.FirstChild; b != nil && (b.NextSibling == nil || b.NextSibling.Data != "&") {
			t.Errorf("%s: reference after the element not decoded as text", name)
		}
		if p := el.NextSibling; p == nil || p.Data != "p" {
			t.Errorf("%s: element did not end at its end tag", name)
		}
	}
}
