package web_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/umpty/hookhold/internal/assert"
	"github.com/umpty/hookhold/internal/intake"
	"github.com/umpty/hookhold/internal/signature"
	"github.com/umpty/hookhold/internal/store"
	"github.com/umpty/hookhold/internal/web"
)

const (
	code         = "SETUPCODE"
	phrase       = "a quiet lamp in june"
	passwordName = "password"
	inboxes      = "/inboxes"
	firstInbox   = "/inboxes/1"
	deletion     = "/inboxes/1/delete"
	viewed       = "text"
	missing      = "/nothing"
)

type site struct {
	*store.Store

	address string
	client  *http.Client
	web     *web.Web
}

func open(t *testing.T) *site {
	t.Helper()

	storage, err := store.Open(t.Context(), store.Options{Directory: t.TempDir()})
	assert.OK(t, err)

	server := httptest.NewUnstartedServer(nil)
	own := &url.URL{Scheme: "http", Host: server.Listener.Addr().String()}

	pages, err := web.New(storage, &web.Options{
		URL: own, Public: &url.URL{Scheme: "https", Host: "hooks.example.com"}, Keep: 30 * 24 * time.Hour, Version: "v1",
		SetupCode: code, Log: slog.New(slog.DiscardHandler), Now: func() time.Time { return time.Unix(0, 0) },
		Connected: func(target int64) bool { return target == 2 },
	})
	assert.OK(t, err)

	server.Config.Handler = pages
	server.Start()
	t.Cleanup(func() {
		server.Close()
		assert.Close(t, storage)
	})

	return &site{Store: storage, address: server.URL, client: browser(t), web: pages}
}

func browser(t *testing.T) *http.Client {
	t.Helper()

	jar, err := cookiejar.New(nil)
	assert.OK(t, err)

	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func signedIn(t *testing.T) *site {
	t.Helper()

	site := open(t)
	if got := site.post(t, "/setup", "code", code, passwordName, phrase); got.status != http.StatusSeeOther {
		t.Fatalf("setup: %d %s", got.status, got.body)
	}

	return site
}

type answer struct {
	status int
	to     string
	body   string
	header http.Header
}

func (s *site) do(t *testing.T, request *http.Request) answer {
	t.Helper()

	response, err := s.client.Do(request)
	assert.OK(t, err)

	body, err := io.ReadAll(response.Body)
	assert.OK(t, errors.Join(err, response.Body.Close()))

	return answer{response.StatusCode, response.Header.Get("Location"), string(body), response.Header}
}

func (s *site) request(t *testing.T, method, path string, form url.Values) *http.Request {
	t.Helper()

	request, err := http.NewRequestWithContext(t.Context(), method, s.address+path, strings.NewReader(form.Encode()))
	assert.OK(t, err)

	if form != nil {
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}

	return request
}

func (s *site) get(t *testing.T, path string) answer {
	t.Helper()

	return s.do(t, s.request(t, http.MethodGet, path, nil))
}

func (s *site) post(t *testing.T, path string, fields ...string) answer {
	t.Helper()

	form := url.Values{}
	for pair := range slices.Chunk(fields, 2) {
		form.Add(pair[0], pair[len(pair)-1])
	}

	return s.do(t, s.request(t, http.MethodPost, path, form))
}

func (s *site) inbox(t *testing.T, scheme signature.Scheme) *store.Inbox {
	t.Helper()

	inbox, err := s.CreateInbox(t.Context(), "Shop <b>", scheme)
	assert.OK(t, err)

	return &inbox
}

func (s *site) add(t *testing.T, inbox *store.Inbox, path, headers, body string) string {
	t.Helper()

	uid, err := s.Add(&store.Arrival{
		InboxID: inbox.ID, ReceivedAt: time.Now(), Sender: "192.0.2.1", Method: "POST", Path: path,
		Head: []byte("POST /in/x" + path + " HTTP/1.1\r\nHost: x\r\n" + headers + "\r\n"), Body: []byte(body), Signature: signature.Unchecked,
	})
	assert.OK(t, err)

	return uid
}

func contains(t *testing.T, got answer, status int, texts ...string) {
	t.Helper()
	assert.Equal(t, "status", got.status, status)
	assert.Contains(t, got.body, texts...)
}

func lacks(t *testing.T, got answer, texts ...string) {
	t.Helper()
	assert.Lacks(t, got.body, texts...)
}

func leads(t *testing.T, got answer, to string) {
	t.Helper()

	if got.status != http.StatusSeeOther || got.to != to {
		t.Errorf("answer = %d to %q, want to %q\n%s", got.status, got.to, to, got.body)
	}
}

func TestFirstPasswordNeedsTheCode(t *testing.T) {
	t.Parallel()

	site := open(t)
	leads(t, site.get(t, "/"), "/setup")
	leads(t, site.get(t, "/login"), "/setup")
	contains(t, site.get(t, "/setup"), http.StatusOK, "Setup code")
	contains(t, site.post(t, "/setup", "code", "", passwordName, phrase), http.StatusUnprocessableEntity, "Not the code")
	contains(t, site.post(t, "/setup", "code", "WRONG", passwordName, phrase), http.StatusUnprocessableEntity, "Not the code")
	contains(t, site.post(t, "/setup", "code", code, passwordName, "short"), http.StatusUnprocessableEntity, "At least 15 characters")

	leads(t, site.post(t, "/setup", "code", " setup code ", passwordName, phrase), "/inboxes/new")
	contains(t, site.get(t, "/settings"), http.StatusOK, "30 days", "v1")
	leads(t, site.post(t, "/setup", "code", code, passwordName, "another long password"), "/login")
	leads(t, site.get(t, "/setup"), "/login")
	leads(t, site.get(t, "/login"), "/")
}

func TestSignsInAndOut(t *testing.T) {
	t.Parallel()

	site := signedIn(t)
	leads(t, site.post(t, "/logout"), "/login")
	leads(t, site.get(t, "/"), "/login")
	leads(t, site.get(t, "/requests/x?view=hex"), "/login?to=%2Frequests%2Fx%3Fview%3Dhex")
	contains(t, site.post(t, "/login", passwordName, "wrong"), http.StatusUnprocessableEntity, "Wrong password")
	contains(t, site.post(t, "/login", passwordName, strings.Repeat("x", 1000)), http.StatusUnprocessableEntity, "Wrong password")

	for to, want := range map[string]string{
		"/requests/x?view=hex": "/requests/x?view=hex", "": "/", "//evil.example": "/", "https://evil.example": "/", `/\evil.example`: "/",
	} {
		leads(t, site.post(t, "/login", passwordName, phrase, "to", to), want)
	}
}

func TestLimitsGuesses(t *testing.T) {
	t.Parallel()

	site := signedIn(t)
	site.post(t, "/logout")

	limited := 0

	for range 12 {
		if site.post(t, "/login", passwordName, "wrong").status == http.StatusTooManyRequests {
			limited++
		}
	}

	if limited < 2 {
		t.Errorf("%d of 12 attempts were refused", limited)
	}

	contains(t, site.post(t, "/login", passwordName, phrase), http.StatusTooManyRequests, "Too many attempts")

	request := site.request(t, http.MethodPost, "/login", url.Values{passwordName: {phrase}})
	request.Header.Set("X-Forwarded-For", "192.0.2.1, 192.0.2.7")
	leads(t, site.do(t, request), "/")
}

func TestStrangersDoNotSpendTheTriesOfOthers(t *testing.T) {
	t.Parallel()

	site := signedIn(t)
	guess := func(from string) int {
		request := site.request(t, http.MethodPost, "/login", url.Values{passwordName: {"wrong"}})
		request.Header.Set("X-Forwarded-For", from)

		return site.do(t, request).status
	}

	limited := 0

	for number := range 12 {
		if guess(fmt.Sprintf("2001:db8:0:1::%x", number)) == http.StatusTooManyRequests {
			limited++
		}

		site.post(t, "/login", passwordName, "wrong")
	}

	assert.Equal(t, "one network of addresses is one visitor", limited, 2)
	assert.Equal(t, "another network", guess("2001:db8:0:2::1"), http.StatusUnprocessableEntity)
	assert.Equal(t, "nonsense", guess("x"), http.StatusUnprocessableEntity)
	leads(t, site.post(t, "/settings/password", "old", phrase, passwordName, "another long phrase"), "/settings")
}

func TestKnowsWhoIsSignedIn(t *testing.T) {
	t.Parallel()

	site := signedIn(t)
	request := site.request(t, http.MethodGet, "/", nil)
	assert.True(t, "a stranger", !site.web.Knows(request))

	for _, cookie := range site.client.Jar.Cookies(request.URL) {
		request.AddCookie(cookie)
	}

	assert.True(t, "the owner", site.web.Knows(request))
	assert.OK(t, site.Close())
	assert.True(t, "nobody without a database", !site.web.Knows(request))
}

func TestEverythingNeedsASession(t *testing.T) {
	t.Parallel()

	site := signedIn(t)
	uid := site.add(t, site.inbox(t, signature.Scheme{}), "", "", "secret payload")
	stranger := browser(t)
	site.client = stranger

	for _, path := range []string{
		"/", "/requests/" + uid, "/requests/" + uid + "/body", "/requests/" + uid + "/raw", inboxes, "/inboxes/new", firstInbox,
		deletion, "/settings", missing,
	} {
		if got := site.get(t, path); got.status != http.StatusSeeOther || !strings.HasPrefix(got.to, "/login") || strings.Contains(got.body, "payload") {
			t.Errorf("GET %s: %d to %q", path, got.status, got.to)
		}
	}

	contains(t, site.get(t, "/live"), http.StatusUnauthorized)

	for _, path := range []string{inboxes, firstInbox, deletion, "/inboxes/1/refused", "/settings/password", "/logout", "/replay", "/delete", firstTarget, "/targets/1/pause", targetDeletion, firstTargets} {
		if got := site.post(t, path, "name", "x"); got.status != http.StatusUnauthorized {
			t.Errorf("POST %s: %d", path, got.status)
		}
	}

	left := assert.Must(site.Inboxes(t.Context()))(t)
	assert.True(t, "a stranger changed nothing", len(left) == 1 && left[0].Name == "Shop <b>")
}

func TestRefusesOtherSites(t *testing.T) {
	t.Parallel()

	site := signedIn(t)

	for name, value := range map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"} {
		request := site.request(t, http.MethodPost, inboxes, url.Values{"name": {"x"}})
		request.Header.Set(name, value)
		contains(t, site.do(t, request), http.StatusForbidden, "another site")
	}

	request := site.request(t, http.MethodGet, "/settings", nil)
	request.Host = "evil.example"
	contains(t, site.do(t, request), http.StatusMisdirectedRequest, "HOOKHOLD_URL")

	request = site.request(t, http.MethodGet, "/settings", nil)
	request.Host = "localhost:" + request.URL.Port()
	leads(t, site.do(t, request), "/login?to=%2Fsettings")
}

func TestSendsSafeHeaders(t *testing.T) {
	t.Parallel()

	site := signedIn(t)
	uid := site.add(t, site.inbox(t, signature.Scheme{}), "", "", "<script>alert(1)</script>")

	for _, path := range []string{"/", "/requests/" + uid, "/requests/" + uid + "/body", missing} {
		header := site.get(t, path).header
		for name, want := range map[string]string{
			"Content-Security-Policy": "default-src 'none'", "X-Content-Type-Options": "nosniff", "Referrer-Policy": "no-referrer", "Cache-Control": "no-store",
		} {
			if got := header.Get(name); !strings.HasPrefix(got, want) {
				t.Errorf("%s: %s = %q, want %q", path, name, got, want)
			}
		}
	}

	file := site.get(t, "/requests/"+uid+"/body")
	if file.header.Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(file.header.Get("Content-Disposition"), "attachment") ||
		!strings.Contains(file.header.Get("Content-Security-Policy"), "sandbox") || file.body != "<script>alert(1)</script>" {
		t.Errorf("body: %v %q", file.header, file.body)
	}

	raw := site.get(t, "/requests/"+uid+"/raw")
	if raw.body != "POST /in/x HTTP/1.1\r\nHost: x\r\n\r\n<script>alert(1)</script>" {
		t.Errorf("raw = %q", raw.body)
	}
}

func TestShowsHostileContentAsText(t *testing.T) {
	t.Parallel()

	site := signedIn(t)
	inbox := site.inbox(t, signature.Scheme{})
	attack := `"><script>alert(1)</script><img src=x onerror=alert(1)>`
	uid := site.add(t, inbox, "/"+attack, "X-"+attack+": "+attack+"\r\n", `{"a":"`+"\u202e\u200b\x1b[31m"+`<script>alert(1)</script>"}`)

	for _, path := range []string{"/", "/requests/" + uid, "/requests/" + uid + "?view=text", inboxes, firstInbox, "/?q=" + url.QueryEscape(attack)} {
		got := site.get(t, path)
		contains(t, got, http.StatusOK)
		lacks(t, got, "<script>alert", "<img src=x", "Shop <b>", "\u202e", "\u200b", "\x1b")
	}

	contains(t, site.get(t, "/requests/"+uid+"?view=text"), http.StatusOK, `<b class="mark">\u{202e}</b>`, `\x1b`, "&lt;script&gt;")
}

func TestShowsBodies(t *testing.T) {
	t.Parallel()

	site := signedIn(t)
	inbox := site.inbox(t, signature.Scheme{})

	for _, test := range []struct{ name, body, view, want string }{
		{"JSON", `{"b":1.0,"b":12345678901234567890}`, "", "&#34;b&#34;: 1.0,\n  &#34;b&#34;: 12345678901234567890"},
		{"JSON as text", `{"b":1.0}`, viewed, "<pre tabindex=\"0\">{&#34;b&#34;:1.0}</pre>"},
		{viewed, "a=b\r\nc", "", "a=b\nc"},
		{"text asked as JSON", "a=b", "json", ">a=b</pre>"},
		{"bytes", "\xff\x00", "", "00000000  ff 00"},
		{"bytes as text", "\xff\x00", viewed, `\xff`},
		{"deep", strings.Repeat("[", 5000) + strings.Repeat("]", 5000), "", "[[[["},
		{"long", strings.Repeat("x", 300<<10), "", "The first 262144 bytes"},
		{"long bytes", strings.Repeat("\xff", 300<<10), "", "The first 16384 bytes"},
		{"nothing", "", "", "Body, 0 B"},
	} {
		uid := site.add(t, inbox, "", "", test.body)
		got := site.get(t, "/requests/"+uid+"?view="+test.view)

		if got.status != http.StatusOK || !strings.Contains(got.body, test.want) {
			t.Errorf("%s: %d, %q is missing", test.name, got.status, test.want)
		}

		if len(got.body) > 2<<20 {
			t.Errorf("%s: a page of %d bytes", test.name, len(got.body))
		}
	}
}

func TestHidesWhatGivesAccess(t *testing.T) {
	t.Parallel()

	site := signedIn(t)
	headers := "Authorization: Bearer geheim\r\nCookie: a=geheim\r\nX-Gitlab-Token: geheim\r\nX-Api-Key: geheim\r\nX-Folded-Secret: geheim-1\r\n geheim-2\r\nX-Plain: shown\r\n"
	uid := site.add(t, site.inbox(t, signature.Scheme{}), "?token=geheim&api%5Fkey=geheim&page=2", headers, "body")

	lacks(t, site.get(t, "/"), "geheim")

	page := site.get(t, "/requests/"+uid)
	lacks(t, page, "geheim")
	contains(t, page, http.StatusOK, "shown", "page=2", "Show hidden values", "X-Gitlab-Token")

	if got := strings.Count(site.get(t, "/requests/"+uid+"?show=all").body, "geheim"); got != 8 {
		t.Errorf("%d values are shown, want 8", got)
	}
}

func TestManagesInboxes(t *testing.T) {
	t.Parallel()

	site := signedIn(t)
	leads(t, site.get(t, "/"), inboxes)
	contains(t, site.get(t, inboxes), http.StatusOK, "No inboxes yet")
	contains(t, site.get(t, "/inboxes/new"), http.StatusOK, "Standard Webhooks")
	contains(t, site.post(t, inboxes, "name", "  "), http.StatusUnprocessableEntity, "A name is needed")
	contains(t, site.post(t, inboxes, "name", strings.Repeat("x", 81)), http.StatusUnprocessableEntity, "At most 80 characters")
	contains(t, site.post(t, inboxes, "name", "x", "provider", "stripe"), http.StatusUnprocessableEntity, "A secret is needed")
	contains(t, site.post(t, inboxes, "name", "x", "provider", "other", "secrets", "x"), http.StatusUnprocessableEntity, "Unknown provider")
	contains(t, site.post(t, inboxes, "name", "x", "provider", "stripe", "secrets", strings.Repeat("x\n", 6)), http.StatusUnprocessableEntity, "At most 5 secrets")

	leads(t, site.post(t, inboxes, "name", "Pay\nments", "provider", "stripe", "secrets", " geheim-1 \r\n\r\ngeheim-2"), firstInbox)

	page := site.get(t, firstInbox)
	contains(t, page, http.StatusOK, "https://hooks.example.com/in/", "2 saved, empty keeps them", `value="Pay ments"`)
	lacks(t, page, "geheim")

	expect := func(provider signature.Provider, secrets ...string) {
		t.Helper()

		inbox, err := site.Inbox(t.Context(), 1)
		assert.OK(t, err)

		if inbox.Scheme.Provider != provider || strings.Join(inbox.Scheme.Secrets, " ") != strings.Join(secrets, " ") {
			t.Errorf("scheme = %+v, want %s %v", inbox.Scheme, provider, secrets)
		}
	}

	expect(signature.Stripe, "geheim-1", "geheim-2")
	leads(t, site.post(t, firstInbox, "name", "New", "provider", "stripe", "secrets", ""), "/inboxes/1?saved")
	expect(signature.Stripe, "geheim-1", "geheim-2")
	contains(t, site.get(t, "/inboxes/1?saved"), http.StatusOK, "Saved")
	contains(t, site.post(t, firstInbox, "name", "New", "provider", "slack", "secrets", ""), http.StatusUnprocessableEntity, "A secret is needed")
	lacks(t, site.post(t, firstInbox, "name", "", "provider", "slack", "secrets", "geheim-3"), "geheim")
	leads(t, site.post(t, firstInbox, "name", "New", "provider", "", "secrets", "x"), "/inboxes/1?saved")
	expect(signature.None)

	assert.OK(t, site.Refuse(t.Context(), 1, "too large", 7))
	assert.OK(t, site.Refuse(t.Context(), 1, intake.Unsigned, 5))
	contains(t, site.get(t, inboxes), http.StatusOK, `href="/inboxes/1#refused">7</a>`, `href="/inboxes/1#refused">5 not kept</a>`)
	contains(t, site.get(t, firstInbox), http.StatusOK, "too large")
	leads(t, site.post(t, "/inboxes/1/refused"), inboxes)
	lacks(t, site.get(t, firstInbox), "too large")

	contains(t, site.get(t, deletion), http.StatusOK, "0 requests are deleted")
	leads(t, site.post(t, deletion), inboxes)

	for _, path := range []string{firstInbox, deletion, "/inboxes/x", "/requests/x", "/requests/x/body", missing} {
		contains(t, site.get(t, path), http.StatusNotFound, "Not found")
	}

	contains(t, site.post(t, firstInbox, "name", "x"), http.StatusNotFound)
	contains(t, site.post(t, deletion), http.StatusNotFound)
}

func TestChecksSignaturesAgain(t *testing.T) {
	t.Parallel()

	site := signedIn(t)
	inbox := site.inbox(t, signature.Scheme{Provider: signature.GitHub, Secrets: []string{"wrong"}})
	uid := site.add(t, inbox, "", "X-Hub-Signature-256: sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17\r\n", "Hello, World!")

	contains(t, site.get(t, "/requests/"+uid), http.StatusOK, `with the present settings <span class="bad">Wrong</span>`)
	site.post(t, firstInbox, "name", "x", "provider", "github", "secrets", "It's a Secret to Everybody")
	contains(t, site.get(t, "/requests/"+uid), http.StatusOK, `with the present settings <span class="good">Valid</span>`)
}

func TestListsRequests(t *testing.T) {
	t.Parallel()

	site := signedIn(t)
	inbox := site.inbox(t, signature.Scheme{})
	contains(t, site.get(t, "/"), http.StatusOK, "No requests yet", "https://hooks.example.com/in/"+inbox.Key)

	for number := range 60 {
		site.add(t, inbox, "/n"+strconv.Itoa(number), "", "body "+strconv.Itoa(number))
	}

	first := site.get(t, "/")
	contains(t, first, http.StatusOK, "/n59<", "/n10<", "Older", "data-live")
	lacks(t, first, "/n9<")

	_, rest, _ := strings.Cut(first.body, `class="button" href="/?before=`)
	number, _, _ := strings.Cut(rest, `"`)
	second := site.get(t, "/?before="+number)
	contains(t, second, http.StatusOK, "/n9<", "/n0<")
	lacks(t, second, "/n10<", "Older", "data-live")

	found := site.get(t, "/?q=body+17&inbox=1")
	contains(t, found, http.StatusOK, "/n17<", `value="body 17"`)
	lacks(t, found, "/n16<")
	contains(t, site.get(t, "/?q=absent"), http.StatusOK, "Nothing found.")
	contains(t, site.get(t, "/?show=failed"), http.StatusOK, "Nothing found.", `<option value="failed" selected>`)
	contains(t, site.get(t, "/?before=-1&inbox=x&show=x"), http.StatusOK, "Nothing found.")
}

func TestChangesThePassword(t *testing.T) {
	t.Parallel()

	site := signedIn(t)
	other := browser(t)
	own := site.client

	site.client = other
	leads(t, site.post(t, "/login", passwordName, phrase), "/")
	site.client = own

	contains(t, site.post(t, "/settings/password", "old", "wrong", passwordName, "another long password"), http.StatusUnprocessableEntity, "Wrong password")
	contains(t, site.post(t, "/settings/password", "old", phrase, passwordName, "passwordpassword"), http.StatusUnprocessableEntity, "Too easy to guess")
	leads(t, site.post(t, "/settings/password", "old", phrase, passwordName, "another long phrase"), "/settings")
	contains(t, site.get(t, "/settings"), http.StatusOK)

	site.client = other
	leads(t, site.get(t, "/settings"), "/login?to=%2Fsettings")
	contains(t, site.post(t, "/login", passwordName, phrase), http.StatusUnprocessableEntity)
}

func TestTellsWhenSomethingChanges(t *testing.T) {
	t.Parallel()

	site := signedIn(t)
	inbox := site.inbox(t, signature.Scheme{})

	response, err := site.client.Do(site.request(t, http.MethodGet, "/live", nil))
	assert.OK(t, err)

	defer assert.Close(t, response.Body)

	read := func(until string) {
		t.Helper()

		var got strings.Builder

		buffer := make([]byte, 1)
		for !strings.HasSuffix(got.String(), until) {
			if _, err := response.Body.Read(buffer); err != nil {
				t.Fatalf("after %q: %v", got.String(), err)
			}

			got.Write(buffer)
		}
	}

	read("retry: 3000\n\n")

	stop := make(chan struct{})
	done := make(chan struct{})

	go func() {
		defer close(done)

		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
				if _, err := site.Add(&store.Arrival{InboxID: inbox.ID, ReceivedAt: time.Now()}); err != nil {
					t.Errorf("add: %v", err)
				}
			}
		}
	}()

	read("event: change\ndata:\n\n")
	close(stop)
	<-done
	site.web.Stop()

	if _, err := io.ReadAll(response.Body); err != nil {
		t.Errorf("the connection was cut: %v", err)
	}
}

func TestServesAssets(t *testing.T) {
	t.Parallel()

	site := open(t)
	page := site.get(t, "/setup").body

	for _, name := range []string{"app", "style", "tokens", "logo"} {
		_, rest, found := strings.Cut(page, `"/static/`+name+".")
		if !found {
			t.Fatalf("%s is not on the page", name)
		}

		file, _, _ := strings.Cut(rest, `"`)

		got := site.get(t, "/static/"+name+"."+file)
		if got.status != http.StatusOK || !strings.Contains(got.header.Get("Cache-Control"), "immutable") {
			t.Errorf("%s: %d %v", name, got.status, got.header)
		}
	}

	contains(t, site.get(t, "/static/app.js"), http.StatusNotFound)
}

func TestShowsTheMarkOfTheProject(t *testing.T) {
	t.Parallel()

	mark := assert.Must(os.ReadFile("../../.github/logo.svg"))(t)
	shown := assert.Must(os.ReadFile("static/logo.svg"))(t)
	assert.True(t, "it is the same file", bytes.Equal(mark, shown))
}

func TestSecuresTheCookieOverHTTPS(t *testing.T) {
	t.Parallel()

	storage, err := store.Open(t.Context(), store.Options{Directory: t.TempDir()})
	assert.OK(t, err)

	defer assert.Close(t, storage)

	own := &url.URL{Scheme: "https", Host: "hooks.example.com"}
	pages, err := web.New(storage, &web.Options{URL: own, Public: own, SetupCode: code, Log: slog.New(slog.DiscardHandler), Now: time.Now})
	assert.OK(t, err)

	form := url.Values{"code": {code}, passwordName: {phrase}}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://hooks.example.com:443/setup", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	recorder := httptest.NewRecorder()
	pages.ServeHTTP(recorder, request)

	cookie := recorder.Header().Get("Set-Cookie")
	for _, want := range []string{"__Host-hookhold=", "Secure", "HttpOnly", "SameSite=Lax", "Path=/"} {
		if !strings.Contains(cookie, want) {
			t.Errorf("cookie = %q, want %s", cookie, want)
		}
	}

	if recorder.Header().Get("Strict-Transport-Security") == "" {
		t.Error("nothing asks the browser to stay with HTTPS")
	}
}

func TestJudgesPasswords(t *testing.T) {
	t.Parallel()

	for text, want := range map[string]error{
		"fourteen chars": web.ErrShort, "a quiet lamp in june": nil, strings.Repeat("ab cde", 50): web.ErrLong,
		"aaaaaaaaaaaaaaaaaaaa": web.ErrCommon, "Password123456789": web.ErrCommon, "qwertyuiopasdfghjkl": web.ErrCommon,
		"correct horse battery staple": web.ErrCommon, "\u00e9t\u00e9 \u00e0 la plage noire": nil,
	} {
		assert.Is(t, text, web.CheckPassword(text), want)
	}
}
