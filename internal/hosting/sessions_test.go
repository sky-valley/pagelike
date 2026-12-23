package hosting

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sky-valley/pagelike/internal/httpapi"
	"github.com/sky-valley/pagelike/internal/server"
	"github.com/sky-valley/pagelike/internal/site"
)

// authority is an identity authority a test controls. It redeems a ticket
// into a session reference named after it, accepts a session until told to
// refuse it, and keeps every validation it is asked for.
type authority struct {
	mu        sync.Mutex
	refused   map[string]bool // "site/session"
	down      bool
	asked     []string // "site/session", one per validation
	answering func()   // runs while a validation is being answered
}

func (a *authority) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var in map[string]string
	json.NewDecoder(r.Body).Decode(&in)
	a.mu.Lock()
	defer a.mu.Unlock()
	if r.URL.Path != "/redeem" && a.answering != nil {
		a.answering()
	}
	if a.down {
		w.WriteHeader(503)
		return
	}
	if r.URL.Path == "/redeem" {
		json.NewEncoder(w).Encode(map[string]any{"subject": in["ticket"], "session": "remote-" + in["ticket"], "expiresAt": time.Now().Add(time.Hour).UnixMilli()})
		return
	}
	key := in["site"] + "/" + in["session"]
	a.asked = append(a.asked, key)
	if a.refused[key] {
		w.WriteHeader(401)
		return
	}
	w.WriteHeader(204)
}

func (a *authority) refuse(key string, refused bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.refused == nil {
		a.refused = map[string]bool{}
	}
	a.refused[key] = refused
}

func (a *authority) outage(down bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.down = down
}

// validations counts how often the authority was asked about key.
func (a *authority) validations(key string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, k := range a.asked {
		if k == key {
			n++
		}
	}
	return n
}

// testClock is the time the session memory goes by in a test.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type sessionHost struct {
	t     *testing.T
	h     *Server
	auth  *authority
	clock *testClock
}

// newSessionHost serves the sites "one" and "two", each open to
// participation, behind an authority and a clock the test controls.
func newSessionHost(t *testing.T) *sessionHost {
	t.Helper()
	auth := &authority{}
	issuer := httptest.NewServer(auth)
	t.Cleanup(issuer.Close)
	reg, err := site.NewRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	core := server.New(server.Config{Domain: "content.example", TrustProxy: true}, reg, nil, nil)
	h, err := New(Config{Domain: "content.example", AdminToken: "admin-secret", EdgeToken: "edge-secret", IdentityURL: issuer.URL, IdentityToken: "issuer-secret", FrameOrigins: []string{"https://app.example"}}, core)
	if err != nil {
		t.Fatal(err)
	}
	clock := &testClock{t: time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)}
	h.now = clock.now
	x := &sessionHost{t: t, h: h, auth: auth, clock: clock}
	rule := func(method string) string {
		return `<div itemscope itemtype="https://pagelove.org/AuthorizationRule"><meta itemprop="actor" content="users"><meta itemprop="resource" content="/data/*"><meta itemprop="method" content="` + method + `"><meta itemprop="action" content="Allow"></div>`
	}
	for _, name := range []string{"one", "two"} {
		b, _ := json.Marshal(Installation{Generation: 1, Version: "v1", Participation: true, Files: map[string][]byte{"index.html": []byte("<h1>Hello</h1>"), "rules.html": []byte(rule("GET") + rule("POST")), "data/list.html": []byte(`<ul id="items"></ul>`)}})
		r := httptest.NewRequest("PUT", "https://upstream/v1/sites/"+name, strings.NewReader(string(b)))
		r.Header.Set("Authorization", "Bearer admin-secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 204 {
			t.Fatalf("install %s: %d %s", name, w.Code, w.Body.String())
		}
	}
	return x
}

func (x *sessionHost) request(site, method, path, body string, ck *http.Cookie) *http.Request {
	r := httptest.NewRequest(method, "https://"+site+".content.example"+path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer edge-secret")
	r.Header.Set("X-Pagelike-Host", site+".content.example")
	r.Header.Set("Origin", "https://"+site+".content.example")
	r.Header.Set("Content-Type", "text/html")
	if method == "POST" && strings.HasPrefix(path, "/data/") {
		r.Header.Set("Range", "selector=#items")
	}
	if ck != nil {
		r.AddCookie(ck)
	}
	return r
}

func (x *sessionHost) call(site, method, path, body string, ck *http.Cookie) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	x.h.ServeHTTP(w, x.request(site, method, path, body, ck))
	return w
}

// signIn redeems a ticket on a site and returns the session cookie.
func (x *sessionHost) signIn(site, who string) *http.Cookie {
	x.t.Helper()
	w := x.call(site, "POST", "/-/session", `{"ticket":"`+who+`"}`, nil)
	if w.Code != 200 || len(w.Result().Cookies()) != 1 {
		x.t.Fatalf("sign in %s on %s: %d %s", who, site, w.Code, w.Body.String())
	}
	return w.Result().Cookies()[0]
}

// signedIn reports whether the site takes the cookie's holder for a
// participant right now.
func (x *sessionHost) signedIn(site string, ck *http.Cookie) bool {
	x.t.Helper()
	w := x.call(site, "GET", "/-/me", "", ck)
	if w.Code != 200 {
		x.t.Fatalf("/-/me: %d %s", w.Code, w.Body.String())
	}
	return strings.Contains(w.Body.String(), `"authenticated":true`)
}

// R-HOST-2: the authority is asked once, then not again until the
// acceptance is at least 45 seconds old, and again once it is 60.
func TestAnAcceptedSessionIsNotAskedAboutAgainWithinTheMinute(t *testing.T) {
	x := newSessionHost(t)
	ck := x.signIn("one", "alice")
	for i := 0; i < 5; i++ {
		if !x.signedIn("one", ck) {
			t.Fatal("an accepted session was not taken for a participant")
		}
	}
	if w := x.call("one", "POST", "/data/list.html", `<li>hello</li>`, ck); w.Code >= 300 {
		t.Fatalf("write: %d %s", w.Code, w.Body.String())
	}
	if n := x.auth.validations("one/remote-alice"); n != 1 {
		t.Fatalf("five reads and a write asked the authority %d times, want 1", n)
	}
	x.clock.advance(44 * time.Second)
	if !x.signedIn("one", ck) || x.auth.validations("one/remote-alice") != 1 {
		t.Fatalf("asked again after 44 seconds: %d validations", x.auth.validations("one/remote-alice"))
	}
	x.clock.advance(16 * time.Second)
	if !x.signedIn("one", ck) {
		t.Fatal("a session the authority still accepts was refused after a minute")
	}
	if n := x.auth.validations("one/remote-alice"); n != 2 {
		t.Fatalf("after a minute the authority was asked %d times in all, want 2", n)
	}
}

// What is remembered does not grow with every session there ever was:
// lapsed acceptances are dropped as new ones are kept.
func TestLapsedAcceptancesAreDropped(t *testing.T) {
	var a acceptedSessions
	at := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	const each = 5000
	for round := 0; round < 4; round++ {
		for i := 0; i < each; i++ {
			a.remember(acceptedSession{site: "one", session: strconv.Itoa(round*each + i)}, at)
		}
		at = at.Add(sessionTrust)
	}
	if n := len(a.until); n > 2*each {
		t.Fatalf("%d acceptances kept after four rounds of %d, each lapsed before the next", n, each)
	}
	for i := 3 * each; i < 4*each; i++ {
		if !a.stands(acceptedSession{site: "one", session: strconv.Itoa(i)}, at.Add(-sessionTrust)) {
			t.Fatalf("acceptance %d, still within its minute, was dropped", i)
		}
	}
}

// R-HOST-2: the minute runs from when the question was sent, not from when
// the answer came. An answer is no newer than its question.
func TestTheMinuteRunsFromTheQuestion(t *testing.T) {
	x := newSessionHost(t)
	ck := x.signIn("one", "alice")
	x.auth.answering = func() { x.clock.advance(20 * time.Second) } // a slow answer
	if !x.signedIn("one", ck) {
		t.Fatal("not signed in")
	}
	x.auth.answering = nil
	x.clock.advance(40 * time.Second)
	if !x.signedIn("one", ck) || x.auth.validations("one/remote-alice") != 2 {
		t.Fatalf("60 seconds after the question the authority had been asked %d times, want 2", x.auth.validations("one/remote-alice"))
	}
}

// R-HOST-2: a revocation takes effect within 60 seconds; neither a refusal
// nor an outage is remembered.
func TestARevokedSessionIsRefusedWithinAMinute(t *testing.T) {
	x := newSessionHost(t)
	ck := x.signIn("one", "alice")
	if !x.signedIn("one", ck) {
		t.Fatal("not signed in")
	}
	x.auth.refuse("one/remote-alice", true)
	x.clock.advance(60 * time.Second)
	if w := x.call("one", "POST", "/data/list.html", `<li>late</li>`, ck); w.Code != 401 {
		t.Fatalf("a write 60 seconds after the revocation: %d, want 401", w.Code)
	}
	if x.signedIn("one", ck) {
		t.Fatal("a revoked session is still a participant after a minute")
	}

	// The refusal is not remembered: the next request asks again.
	x.auth.refuse("one/remote-alice", false)
	if !x.signedIn("one", ck) {
		t.Fatal("a refusal outlived the authority's next answer")
	}

	// Within the minute an outage is not noticed; after it, a write fails
	// and succeeds again as soon as the authority answers.
	x.auth.outage(true)
	if w := x.call("one", "POST", "/data/list.html", `<li>through the outage</li>`, ck); w.Code >= 300 {
		t.Fatalf("a write within a minute of the acceptance, authority down: %d", w.Code)
	}
	x.clock.advance(60 * time.Second)
	if w := x.call("one", "POST", "/data/list.html", `<li>no</li>`, ck); w.Code != 503 {
		t.Fatalf("a write with the acceptance over a minute old and the authority down: %d, want 503", w.Code)
	}
	if w := x.call("one", "GET", "/", "", ck); w.Code != 200 {
		t.Fatalf("an outage broke a public read: %d", w.Code)
	}
	x.auth.outage(false)
	if w := x.call("one", "POST", "/data/list.html", `<li>back</li>`, ck); w.Code >= 300 {
		t.Fatalf("the outage outlived the authority's next answer: %d", w.Code)
	}
}

// R-HOST-2: a refusal that arrives after an acceptance ends what the
// acceptance left, whatever the clock says.
func TestARefusalEndsWhatAnAcceptanceLeft(t *testing.T) {
	x := newSessionHost(t)
	ck := x.signIn("one", "alice")
	if !x.signedIn("one", ck) {
		t.Fatal("not signed in")
	}
	s, err := x.h.core.Sites.Get(t.Context(), "one")
	if err != nil {
		t.Fatal(err)
	}
	x.auth.refuse("one/remote-alice", true)
	x.clock.advance(60 * time.Second)
	if _, status := x.h.resolve(t.Context(), s, ck.Value); status != 401 {
		t.Fatalf("revoked session: %d", status)
	}
	x.clock.advance(-60 * time.Second) // an acceptance sent earlier is still within its minute
	if x.signedIn("one", ck) {
		t.Fatal("a session the authority has refused is trusted on an earlier acceptance")
	}
}

// R-HOST-2: an acceptance is for one site. The same session reference on
// another site is asked about there.
func TestAnAcceptanceIsForOneSite(t *testing.T) {
	x := newSessionHost(t)
	one, two := x.signIn("one", "alice"), x.signIn("two", "alice")
	x.auth.refuse("two/remote-alice", true)
	if !x.signedIn("one", one) {
		t.Fatal("not signed in on the first site")
	}
	if x.signedIn("two", two) {
		t.Fatal("a session refused for one site was trusted on another site's acceptance")
	}
	if n := x.auth.validations("two/remote-alice"); n != 1 {
		t.Fatalf("the second site asked the authority %d times, want 1", n)
	}
}

// R-HOST-2 on an open stream: its checks and the events it delivers ask the
// authority once a minute, and it closes at the first check after a
// revocation's minute is over.
func TestAnOpenStreamAsksTheAuthorityOnceAMinute(t *testing.T) {
	interval := httpapi.SessionCheckInterval
	httpapi.SessionCheckInterval = 10 * time.Millisecond
	t.Cleanup(func() { httpapi.SessionCheckInterval = interval })
	x := newSessionHost(t)
	ck, writer := x.signIn("one", "alice"), x.signIn("one", "bob") // a stream is not sent its own session's writes
	edge := httptest.NewServer(x.h)
	t.Cleanup(edge.Close)
	r, _ := http.NewRequest("GET", edge.URL+"/data/list.html", nil)
	r.Header.Set("Authorization", "Bearer edge-secret")
	r.Header.Set("X-Pagelike-Host", "one.content.example")
	r.Header.Set("Accept", "text/event-stream")
	r.AddCookie(ck)
	resp, err := edge.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("stream: %d", resp.StatusCode)
	}
	lines := make(chan string, 64)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()
	await := func(what string, match func(line string) bool) {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case line, open := <-lines:
				if !open {
					t.Fatalf("the stream closed before %s", what)
				}
				if match(line) {
					return
				}
			case <-deadline:
				t.Fatalf("no %s within 5 seconds", what)
			}
		}
	}
	for i := 0; i < 3; i++ {
		if w := x.call("one", "POST", "/data/list.html", `<li>note</li>`, writer); w.Code >= 300 {
			t.Fatalf("write: %d %s", w.Code, w.Body.String())
		}
		await("the write's event", func(line string) bool { return strings.HasPrefix(line, "id:") })
	}
	time.Sleep(20 * httpapi.SessionCheckInterval)
	if n := x.auth.validations("one/remote-alice"); n != 1 {
		t.Fatalf("an open stream and three events asked the authority about its session %d times, want 1", n)
	}
	if n := x.auth.validations("one/remote-bob"); n != 1 {
		t.Fatalf("three writes asked the authority about the writer %d times, want 1", n)
	}

	x.auth.refuse("one/remote-alice", true)
	x.clock.advance(60 * time.Second)
	deadline := time.After(5 * time.Second)
	for {
		select {
		case _, open := <-lines:
			if !open {
				return
			}
		case <-deadline:
			t.Fatal("the stream of a revoked session was still open a minute after the revocation")
		}
	}
}
