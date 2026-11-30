// Package patterns tests documented application patterns end to end.
package patterns

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sky-valley/pagelike/internal/control"
	"github.com/sky-valley/pagelike/internal/dom"
	_ "github.com/sky-valley/pagelike/internal/features"
	"github.com/sky-valley/pagelike/internal/identity"
	"github.com/sky-valley/pagelike/internal/selector"
	"github.com/sky-valley/pagelike/internal/server"
	"github.com/sky-valley/pagelike/internal/site"
)

// TestRequestsAreData runs the "requests are data" pattern
// (site/content/build/requests-are-data.md): a participant appends a
// request element, a Processor rings the worker, and the worker, signed in
// as an account whose role the rules let answer, writes the answer in
// place; every viewer sees it arrive over the event stream. The worker's
// secrets never reach the page, and its account can do nothing else.
func TestRequestsAreData(t *testing.T) {
	dir := t.TempDir()
	reg, _ := site.NewRegistry(dir)
	ctl, _ := control.Open(dir)
	ctx := context.Background()

	var srvURL string
	var workerCookie string
	rung := make(chan struct{}, 8)
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted) // answer the doorbell at once
		rung <- struct{}{}
	}))
	defer worker.Close()
	answer := func() int {
		// The worker reads the requests document and answers every open one.
		doc := asWorker(t, srvURL, "GET", "/data/asks.html", workerCookie, "", nil)
		root, err := dom.Parse([]byte(doc.body))
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, ask := range selector.MustCompile("li.ask:not(.done)").MatchAll(root) {
			id := dom.AttrOr(ask, "id", "")
			q := strings.TrimSpace(dom.TextContent(ask))
			// Here a real worker calls a model with its secret API key.
			reply := `<li class="ask done" id="` + id + `">` + q + `<output>` + strings.ToUpper(q) + `</output></li>`
			res := asWorker(t, srvURL, "PUT", "/data/asks.html", workerCookie, reply, map[string]string{"Range": "selector=#" + id})
			if res.status != http.StatusPartialContent {
				t.Fatalf("answer: %d %s", res.status, res.body)
			}
			n++
		}
		return n
	}

	if _, err := reg.Create(ctx, "app", site.Settings{DefaultGet: "allow",
		Outbound: &site.OutboundSettings{Allow: []string{strings.TrimPrefix(worker.URL, "http://")}}}); err != nil {
		t.Fatal(err)
	}
	author, _, _ := ctl.CreateKey(ctx, "author", []string{"app"}, 0)
	srv := httptest.NewServer(server.New(server.Config{Domain: "localhost"}, reg, ctl, slog.New(slog.NewTextHandler(io.Discard, nil))))
	defer srv.Close()
	srvURL = srv.URL

	for path, body := range map[string]string{
		"/data/asks.html": `<!DOCTYPE html><html><body><ul id="asks"></ul></body></html>`,
		// Anyone may append an ask; nobody but the worker may change one.
		"/_rules.html": `<!DOCTYPE html><html><body><table>
<tr itemscope itemtype="https://pagelove.org/AuthorizationRule"><td itemprop="actor">*</td><td itemprop="resource">/data/asks.html</td><td itemprop="method">GET</td><td itemprop="selector"></td><td itemprop="action">Allow</td></tr>
<tr itemscope itemtype="https://pagelove.org/AuthorizationRule"><td itemprop="actor">*</td><td itemprop="resource">/data/asks.html</td><td itemprop="method">POST</td><td itemprop="selector">#asks</td><td itemprop="action">Allow</td></tr>
<tr itemscope itemtype="https://pagelove.org/AuthorizationRule"><td itemprop="actor">role:worker</td><td itemprop="resource">/data/asks.html</td><td itemprop="method">PUT</td><td itemprop="selector">#asks > li</td><td itemprop="action">Allow</td></tr>
</table></body></html>`,
		"/_processors.html": `<!DOCTYPE html><html><body>
<div itemscope itemtype="https://pagelove.org/Processor">
  <meta itemprop="resource" content="/data/asks.html">
  <meta itemprop="method" content="POST">
  <div itemprop="action" itemscope itemtype="https://pagelove.org/HttpRequest">
    <meta itemprop="url" content="` + worker.URL + `/ring">
    <meta itemprop="body" content="new ask">
    <meta itemprop="retry" content="3">
  </div>
</div></body></html>`,
	} {
		if r := davDo(t, srv.URL, "PUT", path, author, body, nil); r.status != http.StatusCreated {
			t.Fatalf("install %s: %d %s", path, r.status, r.body)
		}
	}

	// The worker's account, and its session.
	st, err := reg.Get(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Users.Upsert(ctx, identity.User{Sub: "worker", Roles: []string{"worker"}}, "worker-local-test-pw"); err != nil {
		t.Fatal(err)
	}
	workerCookie = signIn(t, srv.URL, "worker", "worker-local-test-pw")

	// A viewer watches the page.
	sreq, _ := http.NewRequest("GET", srv.URL+"/data/asks.html", nil)
	sreq.Host = "app.localhost"
	sreq.Header.Set("Accept", "text/event-stream")
	stream, err := srv.Client().Do(sreq)
	if err != nil || stream.StatusCode != 200 {
		t.Fatalf("subscribe: %v %v", err, stream)
	}
	defer stream.Body.Close()
	events := make(chan string, 64)
	go func() {
		sc := bufio.NewScanner(stream.Body)
		for sc.Scan() {
			events <- sc.Text()
		}
		close(events)
	}()

	// A participant asks; nothing secret is in the page or the request.
	if r := pubDo(t, srv.URL, "POST", "/data/asks.html", `<li class="ask" id="ask-1">hello world</li>`, map[string]string{"Range": "selector=#asks"}); r.status/100 != 2 {
		t.Fatalf("ask: %d %s", r.status, r.body)
	}
	// Participants cannot forge an answer.
	if r := pubDo(t, srv.URL, "PUT", "/data/asks.html", `<li class="ask done" id="ask-1">hello world<output>forged</output></li>`, map[string]string{"Range": "selector=#ask-1"}); r.status/100 == 2 {
		t.Fatalf("a participant answered: %d", r.status)
	}
	select {
	case <-rung:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker was never rung")
	}
	if n := answer(); n != 1 {
		t.Fatalf("answered %d asks", n)
	}
	if n := answer(); n != 0 {
		t.Errorf("a second pass answered %d asks: the document is the queue, so retries are idempotent", n)
	}

	deadline := time.After(5 * time.Second)
	for {
		select {
		case line, ok := <-events:
			if !ok {
				t.Fatal("stream ended before the answer arrived")
			}
			if strings.Contains(line, "<output>HELLO WORLD</output>") {
				goto seen
			}
		case <-deadline:
			t.Fatal("the viewer never saw the answer")
		}
	}
seen:
	for path, body := range map[string]string{"/_rules.html": "<p>open</p>", "/index.html": "<p>defaced</p>"} {
		if r := asWorker(t, srv.URL, "PUT", path, workerCookie, body, nil); r.status/100 == 2 {
			t.Errorf("the worker wrote %s: %d", path, r.status)
		}
	}
}

func signIn(t *testing.T, base, user, pw string) string {
	t.Helper()
	req, _ := http.NewRequest("POST", base+"/auth/login", strings.NewReader(url.Values{"username": {user}, "password": {pw}}.Encode()))
	req.Host = "app.localhost"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	for _, c := range resp.Cookies() {
		if c.Value != "" {
			return c.Name + "=" + c.Value
		}
	}
	t.Fatalf("sign-in: %d, no session cookie", resp.StatusCode)
	return ""
}

func asWorker(t *testing.T, base, method, path, cookie, body string, hdr map[string]string) res {
	h := map[string]string{"Cookie": cookie}
	for k, v := range hdr {
		h[k] = v
	}
	return do(t, base, "app.localhost", method, path, "", body, h)
}

type res struct {
	status int
	etag   string
	body   string
}

func do(t *testing.T, base, host, method, path, key, body string, hdr map[string]string) res {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, base+path, rd)
	req.Host = host
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if body != "" && hdr["Content-Type"] == "" {
		req.Header.Set("Content-Type", "text/html")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return res{resp.StatusCode, resp.Header.Get("ETag"), string(b)}
}

func davDo(t *testing.T, base, method, path, key, body string, hdr map[string]string) res {
	return do(t, base, "dav-app.localhost", method, path, key, body, hdr)
}

func pubDo(t *testing.T, base, method, path, body string, hdr map[string]string) res {
	return do(t, base, "app.localhost", method, path, "", body, hdr)
}
