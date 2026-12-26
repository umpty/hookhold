package web_test

import (
	"html"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/umpty/hookhold/internal/assert"
	"github.com/umpty/hookhold/internal/signature"
	"github.com/umpty/hookhold/internal/store"
)

const (
	firstTargets = "/inboxes/1/targets"
	firstTarget  = "/targets/1"
	public       = "https://app.example.com/hooks?token=geheim"
	ticked       = "yes"
	chosen       = "uid"

	targetDeletion = "/targets/1/delete"
	noAddress      = "Needs an address"
	inside         = "in an internal network"
)

func withTarget(t *testing.T) (site *site, inbox *store.Inbox) {
	t.Helper()

	site = signedIn(t)
	inbox = site.inbox(t, signature.Scheme{})
	leads(t, site.post(t, firstTargets, "name", "App", "url", public), "/inboxes/1#targets")

	return site, inbox
}

func TestManagesTargets(t *testing.T) {
	t.Parallel()

	site, _ := withTarget(t)

	page := site.get(t, firstInbox)
	contains(t, page, http.StatusOK, "https://app.example.com<", "Not used yet")
	lacks(t, page, "geheim")
	contains(t, site.get(t, firstTargets), http.StatusOK, "New target")
	contains(t, site.get(t, firstTarget), http.StatusOK, "https://app.example.com/hooks?token=geheim")

	leads(t, site.post(t, firstTarget, "name", "New", "url", "http://10.0.0.1", "internal", ticked, "path", ticked, "order", ticked, "repeats", ticked), "/targets/1?saved")

	want := store.Target{
		ID: 1, InboxID: 1, Name: "New", Kind: store.Address, URL: "http://10.0.0.1", Internal: true, PassPath: true, KeepOrder: true, SkipRepeats: true,
	}
	got := assert.Must(site.Target(t.Context(), 1))(t)
	want.CreatedAt = got.CreatedAt
	assert.Equal(t, "target", got, want)

	leads(t, site.post(t, "/targets/1/pause", "paused", ticked), firstTarget)
	contains(t, site.get(t, firstTarget), http.StatusOK, "Paused", "Resume")
	leads(t, site.post(t, "/targets/1/pause"), firstTarget)
	assert.Equal(t, "target", assert.Must(site.Target(t.Context(), 1))(t), want)

	contains(t, site.get(t, targetDeletion), http.StatusOK, "0 waiting requests are not sent")
	leads(t, site.post(t, targetDeletion), "/inboxes/1#targets")

	for _, path := range []string{firstTarget, targetDeletion, "/targets/1/skip", "/inboxes/9/targets", "/replay?target=1"} {
		contains(t, site.get(t, path), http.StatusNotFound)
	}

	for _, path := range []string{firstTarget, "/targets/1/pause", targetDeletion, "/inboxes/9/targets", "/replay"} {
		contains(t, site.post(t, path, "name", "x", "url", public, "target", "1"), http.StatusNotFound)
	}
}

func TestRefusesTargetsThatCannotWork(t *testing.T) {
	t.Parallel()

	site := signedIn(t)
	site.inbox(t, signature.Scheme{})

	for address, want := range map[string]string{
		"": noAddress, "app.example.com": noAddress, "ftp://app.example.com": noAddress, "https://": noAddress,
		"https://app.example.com/#x": noAddress, "https://app.example.com/" + strings.Repeat("x", 2000): noAddress,
		"http://localhost:3000": inside, "http://127.0.0.1": inside, "http://[::1]/": inside,
		"http://192.168.1.1": inside, "http://169.254.169.254/latest": "never allowed",
	} {
		contains(t, site.post(t, firstTargets, "name", "x", "url", address), http.StatusUnprocessableEntity, want)
	}

	contains(t, site.post(t, firstTargets, "name", "x", "url", "http://169.254.169.254", "internal", ticked), http.StatusUnprocessableEntity, "never allowed")
	contains(t, site.post(t, firstTargets, "name", "", "url", public), http.StatusUnprocessableEntity, "A name is needed")
	leads(t, site.post(t, firstTargets, "name", "x", "url", "http://localhost:3000", "internal", ticked), "/inboxes/1#targets")
	contains(t, site.post(t, firstTarget, "name", "x", "url", "http://localhost:3000"), http.StatusUnprocessableEntity, inside)
}

func (s *site) finish(t *testing.T, state store.State, attempt *store.Attempt) {
	t.Helper()

	target := assert.Must(s.Target(t.Context(), 1))(t)
	due, _, err := s.Due(t.Context(), &target, 100)
	assert.OK(t, err)

	for _, one := range due {
		assert.OK(t, s.Finish(t.Context(), one.ID, attempt, store.Outcome{State: state, NextAt: time.Now().Add(time.Hour)}))
	}
}

func TestShowsDeliveries(t *testing.T) {
	t.Parallel()

	site, inbox := withTarget(t)
	uid := site.add(t, inbox, "", "", "x")
	path := "/requests/" + uid

	contains(t, site.get(t, path), http.StatusOK, "Waiting", "None")
	site.finish(t, store.Waiting, &store.Attempt{StartedAt: time.Now(), Duration: 1500 * time.Millisecond, Status: 502, Error: "Bad Gateway", Answer: []byte("<script>alert(1)</script>\x1b")})

	page := site.get(t, path)
	contains(t, page, http.StatusOK, "next at", "Bad Gateway", "1.5 s", "&lt;script&gt;", `\x1b`)
	lacks(t, page, "<script>alert")
	contains(t, site.get(t, firstTarget), http.StatusOK, "Failing", "Bad Gateway", "Try now", "Skip waiting")
	contains(t, site.get(t, "/"), http.StatusOK, "1 waiting")
	contains(t, site.get(t, "/?show=waiting"), http.StatusOK, uid)

	leads(t, site.post(t, "/targets/1/retry"), firstTarget)
	site.finish(t, store.Failed, &store.Attempt{StartedAt: time.Now(), Status: 500, Error: "no"})
	contains(t, site.get(t, "/inboxes"), http.StatusOK, `href="/?inbox=1&amp;show=failed">1</a>`)
	contains(t, site.get(t, "/?show=failed"), http.StatusOK, "1 failed")

	contains(t, site.post(t, "/replay", "target", "1", chosen, "unknown"), http.StatusNotFound)
	leads(t, site.post(t, "/replay", "target", "1", chosen, uid, "from", "request"), path+"#deliveries")
	contains(t, site.get(t, path), http.StatusOK, "replay", "Failed", "Waiting")
	contains(t, site.get(t, "/targets/1/skip"), http.StatusOK, "1 waiting request is not sent")
	leads(t, site.post(t, "/targets/1/skip"), firstTarget)
	contains(t, site.get(t, path), http.StatusOK, "Skipped")
	leads(t, site.post(t, targetDeletion), "/inboxes/1#targets")
	contains(t, site.get(t, path), http.StatusOK, "deleted", "Bad Gateway")
}

func (s *site) agree(t *testing.T, to string, more ...string) answer {
	t.Helper()

	page := s.get(t, to)
	contains(t, page, http.StatusOK, "newest")

	path := regexp.MustCompile(`class="form" method="post" action="([^"]+)"`).FindStringSubmatch(page.body)[1]
	fields := more

	for _, found := range regexp.MustCompile(`<input type="hidden" name="([^"]+)" value="([^"]*)">`).FindAllStringSubmatch(page.body, -1) {
		fields = append(fields, found[1], html.UnescapeString(found[2]))
	}

	return s.post(t, path, fields...)
}

func (s *site) states(t *testing.T, uid string) string {
	t.Helper()

	request := assert.Must(s.Request(t.Context(), uid))(t)

	var states strings.Builder

	deliveries := assert.Must(s.Deliveries(t.Context(), request.ID))(t)
	for index := range deliveries {
		states.WriteString(strconv.FormatInt(deliveries[index].TargetID, 10) + string(deliveries[index].State) + " ")
	}

	return states.String()
}

func TestReplaysTickedRequestsAtOnce(t *testing.T) {
	t.Parallel()

	site, inbox := withTarget(t)
	uids := []string{site.add(t, inbox, "", "", "0"), site.add(t, inbox, "", "", "1"), site.add(t, inbox, "", "", "2")}
	site.finish(t, store.Failed, &store.Attempt{StartedAt: time.Now(), Status: 500, Error: "no"})

	lacks(t, site.get(t, "/"), "Replay to")
	contains(t, site.get(t, "/?inbox=1"), http.StatusOK, "Replay to", `name="uid"`)
	leads(t, site.post(t, "/replay", "target", "1", chosen, uids[0], chosen, uids[2], "inbox", "1", "show", "failed"), "/?inbox=1&show=failed")
	assert.Equal(t, "states", site.states(t, uids[0])+site.states(t, uids[1]), "1waiting 1failed 1failed ")
}

func TestReplaysEverythingThatWasCounted(t *testing.T) {
	t.Parallel()

	site, inbox := withTarget(t)
	first := site.add(t, inbox, "", "", "body 0")
	site.add(t, inbox, "", "", "other")
	site.finish(t, store.Failed, &store.Attempt{StartedAt: time.Now(), Status: 500, Error: "no"})

	to := "/replay?all=yes&inbox=1&q=body&show=failed&target=1"
	leads(t, site.post(t, "/replay", "target", "1", "all", ticked, "show", "failed", "q", "body", "inbox", "1"), to)
	contains(t, site.get(t, to), http.StatusOK, "1 request is sent again", `name="newest" value="2"`)

	late := site.add(t, inbox, "", "", "body late")
	site.finish(t, store.Failed, &store.Attempt{StartedAt: time.Now(), Status: 500, Error: "no"})

	leads(t, site.post(t, "/replay", "newest", "2", "target", "1", "all", ticked, "show", "failed", "q", "body", "inbox", "1"), "/?inbox=1&q=body&show=failed")
	assert.Equal(t, "the counted one", site.states(t, first), "1waiting 1failed ")
	assert.Equal(t, "the later one", site.states(t, late), "1failed ")
}

// The target that is offered first may have the webhook already.
func TestReplaysOnlyWhatFailedAtTheChosenTarget(t *testing.T) {
	t.Parallel()

	site, inbox := withTarget(t)
	leads(t, site.post(t, firstTargets, "name", "Zulu", "url", public), "/inboxes/1#targets")

	uid := site.add(t, inbox, "", "", "x")
	site.finish(t, store.Delivered, &store.Attempt{StartedAt: time.Now(), Status: 200})
	second := assert.Must(site.Target(t.Context(), 2))(t)
	due, _, err := site.Due(t.Context(), &second, 1)
	assert.OK(t, err)
	assert.OK(t, site.Finish(t.Context(), due[0].ID, &store.Attempt{Error: "no"}, store.Outcome{State: store.Failed}))

	contains(t, site.get(t, "/?inbox=1&show=failed"), http.StatusOK, `<option value="2" selected>`)

	for _, fields := range [][]string{{"all", ticked}, {chosen, uid}} {
		asked := site.post(t, "/replay", append(fields, "target", "1", "show", "failed", "inbox", "1")...)
		contains(t, site.get(t, asked.to), http.StatusOK, "0 requests are sent again", "1 request has another state there and is left out")
		site.agree(t, asked.to)
		assert.Equal(t, "states", site.states(t, uid), "2failed 1delivered ")
	}

	leads(t, site.post(t, "/replay", chosen, uid, "target", "2", "show", "failed", "inbox", "1"), "/?inbox=1&show=failed")
	assert.Equal(t, "states", site.states(t, uid), "2waiting 2failed 1delivered ")
}

func TestAsksBeforeItSendsABadSignature(t *testing.T) {
	t.Parallel()

	site, inbox := withTarget(t)
	good := site.add(t, inbox, "", "", "x")
	forged := assert.Must(site.Add(&store.Arrival{
		InboxID: inbox.ID, ReceivedAt: time.Now(), Head: []byte("POST / HTTP/1.1\r\n\r\n"), Signature: signature.Wrong,
	}))(t)
	site.finish(t, store.Delivered, &store.Attempt{StartedAt: time.Now(), Status: 200})

	for _, fields := range [][]string{{"all", ticked}, {chosen, good, chosen, forged}, {chosen, forged, "from", "request"}} {
		asked := site.post(t, "/replay", append(fields, "target", "1", "inbox", "1")...)
		assert.True(t, "it asks", strings.HasPrefix(asked.to, "/replay?"))
		contains(t, site.get(t, asked.to), http.StatusOK, "1 request with a bad signature too")
		site.agree(t, asked.to)
		assert.Equal(t, "without a tick", site.states(t, forged), "")
	}

	site.agree(t, site.post(t, "/replay", "all", ticked, "target", "1").to, "unsigned", ticked)
	assert.Equal(t, "with a tick", site.states(t, forged), "1waiting ")
}

// After a wrong secret is corrected, what is real has to be told from what is forged.
func TestReplaysWhatTheCorrectedSecretAccepts(t *testing.T) {
	t.Parallel()

	site := signedIn(t)
	inbox := site.inbox(t, signature.Scheme{Provider: signature.GitHub, Secrets: []string{"another"}})
	assert.Must(site.CreateTarget(t.Context(), &store.Target{InboxID: inbox.ID, Name: "App", Kind: store.Connection}))(t)

	const digest = "757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17"

	add := func(digest string) string {
		return assert.Must(site.Add(&store.Arrival{
			InboxID: inbox.ID, ReceivedAt: time.Now(), Signature: signature.Wrong, Body: []byte("Hello, World!"),
			Head: []byte("POST / HTTP/1.1\r\nHost: x\r\nX-Hub-Signature-256: sha256=" + digest + "\r\n\r\n"),
		}))(t)
	}
	good, forged, second := add(digest), add(strings.Repeat("0", 64)), add(digest)

	asked := site.post(t, "/replay", "all", ticked, "target", "1", "show", "unsigned", "inbox", "1")
	contains(t, site.get(t, asked.to), http.StatusOK, "0 requests are sent again", "3 requests with a bad signature too")

	site.post(t, firstInbox, "name", "x", "provider", "github", "secrets", "It's a Secret to Everybody")
	contains(t, site.get(t, asked.to), http.StatusOK, "2 requests are sent again", "1 request with a bad signature too")
	site.agree(t, asked.to)
	assert.Equal(t, "states", []string{site.states(t, good), site.states(t, forged), site.states(t, second)}, []string{"1waiting ", "", "1waiting "})

	leads(t, site.post(t, "/replay", chosen, good, "from", "request", "target", "1"), "/requests/"+good+"#deliveries")
}

func TestDeletesRequests(t *testing.T) {
	t.Parallel()

	site, inbox := withTarget(t)
	first, second, third := site.add(t, inbox, "", "", "1"), site.add(t, inbox, "", "", "2"), site.add(t, inbox, "", "", "3")

	contains(t, site.get(t, "/"), http.StatusOK, "Delete selected", "Delete all found")

	asked := site.post(t, "/delete", chosen, first, "from", "request")
	contains(t, site.get(t, asked.to), http.StatusOK, "1 request is deleted", "1 request still waits for a target")
	assert.Must(site.Request(t.Context(), first))(t)
	leads(t, site.agree(t, asked.to), "/?")

	leads(t, site.agree(t, site.post(t, "/delete", "all", ticked, "q", "2", "inbox", "1").to), "/?inbox=1&q=2")

	for _, uid := range []string{first, second} {
		contains(t, site.get(t, "/requests/"+uid), http.StatusNotFound)
	}

	contains(t, site.get(t, "/requests/"+third), http.StatusOK)
	contains(t, site.get(t, "/delete"), http.StatusOK, "0 requests are deleted")
	lacks(t, site.get(t, "/delete"), "danger")
	leads(t, site.post(t, "/delete", "newest", "99"), "/?")
	contains(t, site.get(t, "/requests/"+third), http.StatusOK)
}

func TestHidesThePasswordOfATarget(t *testing.T) {
	t.Parallel()

	site, _ := withTarget(t)
	stored := func() string { return assert.Must(site.Target(t.Context(), 1))(t).URL }

	leads(t, site.post(t, firstTarget, "name", "App", "url", "https://me:geheim@app.example.com/x"), "/targets/1?saved")

	page := site.get(t, firstTarget)
	contains(t, page, http.StatusOK, `value="https://me:%2A%2A%2A%2A%2A%2A%2A%2A@app.example.com/x"`)
	lacks(t, page, "geheim")

	leads(t, site.post(t, firstTarget, "name", "App", "url", "https://me:%2A%2A%2A%2A%2A%2A%2A%2A@app.example.com/y"), "/targets/1?saved")
	assert.Equal(t, "address", stored(), "https://me:geheim@app.example.com/y")

	refused := site.post(t, firstTarget, "name", "App", "url", "https://me:%2A%2A%2A%2A%2A%2A%2A%2A@evil.example/y")
	contains(t, refused, http.StatusUnprocessableEntity, "The password has to be typed again")
	lacks(t, refused, "geheim")
	lacks(t, site.post(t, firstTarget, "name", "", "url", "https://me:geheim@app.example.com"), "geheim")
	assert.Equal(t, "address", stored(), "https://me:geheim@app.example.com/y")
}

func TestManagesConnections(t *testing.T) {
	t.Parallel()

	site, _ := withTarget(t)
	leads(t, site.post(t, firstTargets, "name", "Laptop", "kind", "connection", "url", "ignored", "order", ticked), "/targets/2")

	page := site.get(t, "/targets/2")
	contains(t, page, http.StatusOK, "Connected", "New token")
	lacks(t, page, `name="url"`, "shown once")
	contains(t, site.get(t, firstInbox), http.StatusOK, "Connection<")

	shown := site.post(t, "/targets/2/token")
	contains(t, shown, http.StatusOK, "shown once", "hookhold listen --server https://hooks.example.com http://localhost:3000")

	_, rest, _ := strings.Cut(shown.body, `id="token-text">`)
	token, _, _ := strings.Cut(rest, "<")
	got := assert.Must(site.TargetByToken(t.Context(), token))(t)
	assert.True(t, "it is the connection, in order", got.ID == 2 && got.KeepOrder && got.URL == "")
	lacks(t, site.get(t, "/targets/2"), token)

	contains(t, site.post(t, "/targets/1/token"), http.StatusNotFound)
	leads(t, site.post(t, "/targets/2", "name", "Laptop"), "/targets/2?saved")
}
