package dom_test

import (
	"testing"

	"github.com/sky-valley/pagelike/internal/dom"
	"golang.org/x/net/html"
)

// sameSpans reports where the spans BuildTree gives with a tree differ from
// the spans ComputeSpans finds for that tree and its source, or "".
func sameSpans(src string) string {
	root, built := dom.BuildTree(src)
	found := dom.ComputeSpans(root, src)
	if !built.Clean || !found.Clean {
		return "not clean"
	}
	elements, differ := 0, ""
	dom.Walk(root, func(n *html.Node) bool {
		if n.Type != html.ElementNode {
			return true
		}
		elements++
		b, ok := built.By[n]
		if f, has := found.By[n]; !ok || !has || b != f {
			differ = "<" + n.Data + ">"
			return false
		}
		return true
	})
	if differ == "" && (len(built.By) != elements || len(found.By) != elements) {
		return "spans for elements that are not in the tree"
	}
	return differ
}

// spanSources are documents written the ways that make spans hard: omitted
// and stray end tags, self-closed and void elements, raw text, misnesting,
// references, comments and processing instructions, and a NUL in a tag's
// name, which the tokenizer gives as three bytes for the one written.
var spanSources = []string{
	"",
	"text only",
	`<ul id="items"><li>a</li><li>b</li></ul>`,
	"<p>a<div>b",
	"<li>a<li>b<li>c",
	"<b><i>x</b>y</i>z",
	"</div><p>stray</p></span>",
	"<br><img src=x><input disabled>",
	"<x/><p/>after<svg><path d='M0 0'/></svg>",
	"<table><tr><td>1<td>2</table>text",
	"<script>if (a < b) { '</p>' }</script><style>p > a {}</style>",
	"<textarea><b>not markup</b></textarea><title>a &amp; b</title>",
	"<noscript><p>x</p></noscript><iframe><b>y</b></iframe><plaintext><i>z</i></plaintext>after",
	"<!DOCTYPE html>\n<html lang=en>\n<head>\n<meta charset=utf-8>\n</head>\n<body>\n<p>x</p>\n</body>\n</html>\n",
	"<!-- c --><?pi x?><p>&copy; &amp &#60; &bogus;</p></ >",
	"<p title=\"a>b\" data-x='</p>'>t</p>",
	"<div><p>unclosed<span>deep",
	"<a><b><c><d></b></a>",
	"\u00a0<p>\u00a0</p>\n\n",
	"<A\x00>",
	"<ul><li\x00 id=odd class='kept'>odd</li\x00><li>next</li></ul>",
	"<p\x00\x00 id=x>t<x\x00/>after",
}

// The engine cuts fragments by the spans BuildTree gives with a document's
// tree, where it once parsed the document a second time to find them
// (ComputeSpans): the two must be the same spans for every source.
func TestBuildTreeGivesTheSpansComputeSpansFinds(t *testing.T) {
	sources := append([]string{}, spanSources...)
	for _, c := range liveStoredForms {
		sources = append(sources, c.src, c.stored)
	}
	for _, src := range sources {
		if d := sameSpans(src); d != "" {
			t.Errorf("%q: %s", src, d)
		}
	}
}

func FuzzBuildTreeGivesTheSpansComputeSpansFinds(f *testing.F) {
	for _, src := range spanSources {
		f.Add(src)
	}
	for _, c := range liveStoredForms {
		f.Add(c.src)
	}
	f.Fuzz(func(t *testing.T, src string) {
		if d := sameSpans(src); d != "" {
			t.Errorf("%q: %s", src, d)
		}
	})
}
