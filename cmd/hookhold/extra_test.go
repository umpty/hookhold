package main_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// These tests need more than a plain checkout: a file system that is small, or a machine that does nothing else.
// The workflow extra gives them both.

const (
	piece    = 200 << 10
	unbound  = "100000"
	pageSize = 2 << 10
)

// TestSurvivesAFullDisk needs a file system of a few megabytes at the path in HOOKHOLD_SMALL_DISK.
func TestSurvivesAFullDisk(t *testing.T) { //nolint:paralleltest // it measures the disk
	small := os.Getenv("HOOKHOLD_SMALL_DISK")
	if small == "" {
		t.Skip("HOOKHOLD_SMALL_DISK is not set")
	}

	coverage.Lock()
	defer coverage.Unlock()

	filler := filepath.Join(small, "filler")
	check(t, os.WriteFile(filler, make([]byte, 4<<20), 0o600)) //nolint:gosec // whoever runs the test chooses the path

	data := filepath.Join(small, "data")
	running := serve(t, data, "--min-free", "0", "--rate", unbound)
	owner := settle(t, running, data)
	confirmed := map[string]string{}
	refused := 0

	// Without a signature an inbox gets only a part of the disk, and would never fill it.
	address := inbox(t, running, owner, "Signed")

	// What cannot be written down must not make the server send the same webhook over and over.
	var calls sync.Map

	app := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		if _, twice := calls.LoadOrStore(request.Header.Get("Hookhold-Id"), true); twice {
			t.Error("a webhook was sent twice")
		}
	}))
	t.Cleanup(app.Close)
	submit(t, owner.client, running.pages+"/inboxes/2/targets", url.Values{nameKey: {"App"}, "url": {app.URL}, "internal": {"yes"}})

	for number := range 1000 {
		body := strconv.Itoa(number) + strings.Repeat("x", piece)

		got := deliver(t, address, signed(body), body)

		switch got.status {
		case http.StatusOK:
			confirmed[got.uid] = body
		case http.StatusServiceUnavailable:
			refused++
		default:
			t.Fatalf("status = %d", got.status)
		}

		if refused == 20 {
			break
		}
	}

	if refused != 20 || len(confirmed) == 0 {
		t.Fatalf("%d confirmed and %d refused, the disk was never full", len(confirmed), refused)
	}

	intact(t, running, owner, confirmed)
	time.Sleep(5 * time.Second)
	calls.Clear()
	running.kill(t)

	before := running.address
	running = serve(t, data, "--min-free", "0", "--rate", unbound)
	intact(t, running, owner, confirmed)

	check(t, os.Remove(filler)) //nolint:gosec // whoever runs the test chooses the path

	const last = "space again"

	got := deliver(t, running.address+strings.TrimPrefix(address, before), signed(last), last)
	if got.status != http.StatusOK {
		t.Fatalf("with space again: %d", got.status)
	}

	confirmed[got.uid] = last
	intact(t, running, owner, confirmed)
	running.stop(t)
	t.Logf("%d confirmed, %d refused", len(confirmed), refused)
}

func intact(t *testing.T, running *server, owner *owner, confirmed map[string]string) {
	t.Helper()

	for uid, body := range confirmed {
		if got := get(t, owner.client, running.pages+"/requests/"+uid+"/body"); got.status != http.StatusOK || got.body != body {
			t.Fatalf("a request that was confirmed is gone or changed: %d", got.status)
		}
	}
}

// TestMeetsItsBudgets measures what docs/brief.md promises. It only runs when HOOKHOLD_BUDGETS is set.
func TestMeetsItsBudgets(t *testing.T) { //nolint:paralleltest // it measures time
	if os.Getenv("HOOKHOLD_BUDGETS") == "" {
		t.Skip("HOOKHOLD_BUDGETS is not set")
	}

	const (
		stored  = 100000
		senders = 50
		rounds  = 400
	)

	coverage.Lock()
	defer coverage.Unlock()

	data := t.TempDir()
	running := serve(t, data, "--rate", unbound)
	owner := settle(t, running, data)
	body := `{"type":"example","text":"` + strings.Repeat("x", pageSize) + `"}`

	fill(t, running, owner, senders, stored/senders, body)
	running.stop(t)

	started := time.Now()
	running = serve(t, data, "--rate", unbound)

	budget(t, "start with 100,000 stored requests", time.Since(started), 500*time.Millisecond)

	began := time.Now()
	times := fill(t, running, owner, senders, rounds, body)
	rate := float64(len(times)) / time.Since(began).Seconds()

	budget(t, "answer to a webhook, 99th percentile", percentile(times, 99), 100*time.Millisecond)
	t.Logf("answer to a webhook, median: %v", percentile(times, 50))
	t.Logf("webhooks per second: %.0f, budget 500", rate)

	if rate < 500 {
		t.Error("too few webhooks per second")
	}

	lists := make([]time.Duration, 0, 200)

	for range 200 {
		begun := time.Now()

		if got := get(t, owner.client, running.pages+"/?inbox=1"); got.status != http.StatusOK {
			t.Fatalf("list: %d", got.status)
		}

		lists = append(lists, time.Since(begun))
	}

	budget(t, "first page of the list, 99th percentile", percentile(lists, 99), 100*time.Millisecond)

	begun := time.Now()
	get(t, owner.client, running.pages+"/?"+url.Values{"q": {"not there"}}.Encode())
	t.Logf("search through everything: %v", time.Since(begun))

	resident := residentMemory(t, running.command.Process.Pid)
	t.Logf("resident memory: %d MB, budget 150 MB", resident>>20)

	if resident > 150<<20 {
		t.Error("too much memory")
	}

	running.stop(t)
}

func fill(t *testing.T, running *server, owner *owner, senders, each int, body string) []time.Duration {
	t.Helper()

	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: senders}}
	defer client.CloseIdleConnections()

	var (
		work  sync.WaitGroup
		mutex sync.Mutex
		times = make([]time.Duration, 0, senders*each)
	)

	for range senders {
		work.Go(func() {
			own := make([]time.Duration, 0, each)

			for range each {
				begun := time.Now()

				got, err := call(t, client, http.MethodPost, running.address+owner.path, "application/json", body)
				if err != nil || got.status != http.StatusOK {
					t.Errorf("send: %d %v", got.status, err)

					return
				}

				own = append(own, time.Since(begun))
			}

			mutex.Lock()
			defer mutex.Unlock()

			times = append(times, own...)
		})
	}

	work.Wait()

	return times
}

func percentile(times []time.Duration, percent int) time.Duration {
	slices.Sort(times)

	return times[len(times)*percent/100]
}

func budget(t *testing.T, what string, took, allowed time.Duration) {
	t.Helper()
	t.Logf("%s: %v, budget %v", what, took, allowed)

	if took > allowed {
		t.Errorf("%s takes too long", what)
	}
}

func residentMemory(t *testing.T, process int) int64 {
	t.Helper()

	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", process))
	check(t, err)

	for line := range strings.Lines(string(status)) {
		if text, found := strings.CutPrefix(line, "VmRSS:"); found {
			size, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(text), " kB"), 10, 64)
			check(t, err)

			return size << 10
		}
	}

	t.Fatal("the system does not say how much memory is used")

	return 0
}
