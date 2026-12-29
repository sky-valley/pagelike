package hosting

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sky-valley/pagelike/internal/dom"
)

// A participant's write to a long list parses the list twice, once as it
// was stored and once as it is stored now: the check of what is about to
// be stored, the response and the index all read the one parse of the new
// list. Such a write once parsed its list six times over.
func TestAParticipantsWriteParsesItsDocumentTwice(t *testing.T) {
	x := newSessionHost(t)
	rule := func(method string) string {
		return `<div itemscope itemtype="https://pagelove.org/AuthorizationRule"><meta itemprop="actor" content="users"><meta itemprop="resource" content="/data/*"><meta itemprop="method" content="` + method + `"><meta itemprop="action" content="Allow"></div>`
	}
	var list strings.Builder
	list.WriteString(`<ul id="items">`)
	for i := 0; i < 2000; i++ {
		fmt.Fprintf(&list, `<li id="n%d">A note of about sixty characters, like the ones people leave.</li>`, i)
	}
	list.WriteString(`</ul>`)
	b, _ := json.Marshal(Installation{Generation: 1, Version: "v1", Participation: true, Files: map[string][]byte{
		"index.html":      []byte("<h1>Hello</h1>"),
		"rules.html":      []byte(rule("GET") + rule("POST") + rule("PUT") + rule("DELETE")),
		"data/list.html":  []byte(list.String()),
		"data/other.html": []byte(`<p id="other">Another document.</p>`),
	}})
	r := httptest.NewRequest("PUT", "https://upstream/v1/sites/notes", strings.NewReader(string(b)))
	r.Header.Set("Authorization", "Bearer admin-secret")
	w := httptest.NewRecorder()
	x.h.ServeHTTP(w, r)
	if w.Code != 204 {
		t.Fatalf("install: %d %s", w.Code, w.Body.String())
	}
	ck := x.signIn("notes", "alice")
	write := func(method, rng, body string) {
		t.Helper()
		r := x.request("notes", method, "/data/list.html", body, ck)
		r.Header.Set("Range", rng)
		w := httptest.NewRecorder()
		x.h.ServeHTTP(w, r)
		if w.Code >= 300 {
			t.Fatalf("%s %s: %d %s", method, rng, w.Code, w.Body.String())
		}
	}
	read := func(path string) int64 {
		t.Helper()
		w := x.call("notes", "GET", path, "", ck)
		if w.Code != http.StatusOK {
			t.Fatalf("read %s: %d %s", path, w.Code, w.Body.String())
		}
		return int64(w.Body.Len())
	}
	for _, c := range []struct{ method, rng, body string }{
		{"POST", "selector=#items", `<li>One more.</li>`},
		{"POST", "selector=#n7; placement=after", `<li>Beside the eighth.</li>`},
		{"PUT", "selector=#n9", `<li id="n9">Changed.</li>`},
		{"DELETE", "selector=#n11", ``},
		{"POST", "selector=#items", `<li>After a removal.</li>`},
	} {
		size := read("/data/list.html")
		before := dom.Tokenized()
		write(c.method, c.rng, c.body)
		// The request that follows brings the index up to date, whatever it
		// is for: here a document of a few bytes.
		read("/data/other.html")
		parsed := dom.Tokenized() - before
		if after := read("/data/list.html"); after > size {
			size = after
		}
		// Twice the list, and the few bytes of the request's own markup and
		// of the other document.
		if parsed > 2*size+2048 {
			t.Errorf("%s %s parsed %d bytes of a list of %d: %.1f times over, want at most 2", c.method, c.rng, parsed, size, float64(parsed)/float64(size))
		}
	}
}
