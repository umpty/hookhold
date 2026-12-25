package web_test

import (
	"net/http"
	"net/url"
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

	contains(t, site.post(t, "/replay", "target", "1", "uid", "unknown"), http.StatusNotFound)
	leads(t, site.post(t, "/replay", "target", "1", "uid", uid, "from", "request"), path+"#deliveries")
	contains(t, site.get(t, path), http.StatusOK, "replay", "Failed", "Waiting")
	contains(t, site.get(t, "/targets/1/skip"), http.StatusOK, "1 waiting request is not sent")
	leads(t, site.post(t, "/targets/1/skip"), firstTarget)
	contains(t, site.get(t, path), http.StatusOK, "Skipped")
	leads(t, site.post(t, targetDeletion), "/inboxes/1#targets")
	contains(t, site.get(t, path), http.StatusOK, "deleted", "Bad Gateway")
}

func TestReplaysFromTheList(t *testing.T) {
	t.Parallel()

	site, inbox := withTarget(t)

	uids := make([]string, 0, 4)
	for number := range 4 {
		uids = append(uids, site.add(t, inbox, "", "", "body "+strconv.Itoa(number)))
	}

	site.finish(t, store.Failed, &store.Attempt{StartedAt: time.Now(), Status: 500, Error: "no"})
	lacks(t, site.get(t, "/"), "Replay to")
	contains(t, site.get(t, "/?inbox=1"), http.StatusOK, "Replay to", `name="uid"`)

	leads(t, site.post(t, "/replay", "target", "1", "uid", uids[0], "uid", uids[2]), "/?inbox=1")
	assert.Equal(t, "failed", len(assert.Must(site.List(t.Context(), store.Filter{Show: store.ShowFailed}, 0, 10))(t).Requests), 2)

	answer := site.post(t, "/replay", "target", "1", "all", ticked, "show", "failed", "q", "body")
	leads(t, answer, "/replay?q=body&show=failed&target=1")

	page := site.get(t, answer.to)
	contains(t, page, http.StatusOK, "2 requests are sent again", `name="newest" value="4"`)
	late := site.add(t, inbox, "", "", "body late")
	site.finish(t, store.Failed, &store.Attempt{StartedAt: time.Now(), Status: 500, Error: "no"})

	leads(t, site.do(t, site.request(t, http.MethodPost, "/replay", url.Values{"target": {"1"}, "newest": {"4"}, "show": {"failed"}, "q": {"body"}})), "/?inbox=1")

	failed := assert.Must(site.List(t.Context(), store.Filter{Show: store.ShowFailed}, 0, 10))(t).Requests
	for index := range failed {
		if failed[index].UID == uids[1] {
			t.Error("a request that was counted is not replayed")
		}
	}

	assert.True(t, "what came later is left alone", failed[0].UID == late)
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
