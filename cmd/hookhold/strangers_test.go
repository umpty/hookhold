package main_test

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// These tests attack a server from outside. They know nothing about its code, so they also run against an older version:
// copy this file there.

const shared = "example-secret"

func signed(body string) string {
	mac := hmac.New(sha256.New, []byte(shared))
	mac.Write([]byte(body))

	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// post sends a webhook on a connection of its own and returns the status, or zero without an answer.
func post(t *testing.T, address, signature, body string) int {
	t.Helper()

	return deliver(t, address, signature, body).status
}

func deliver(t *testing.T, address, signature, body string) answer {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, address, strings.NewReader(body))
	check(t, err)

	request.Close = true
	request.Header.Set("X-Hub-Signature-256", signature)

	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return answer{}
	}

	content, err := io.ReadAll(response.Body)
	check(t, errors.Join(err, response.Body.Close()))

	return answer{response.StatusCode, string(content), response.Header.Get("Hookhold-Id")}
}

// begin opens a connection and sends the start of a request.
func begin(t *testing.T, running *server, path, more string, length, sent int) net.Conn {
	t.Helper()

	host := strings.TrimPrefix(running.address, "http://")

	conn, err := (&net.Dialer{Timeout: patience}).DialContext(t.Context(), "tcp", host)
	if err != nil {
		return nil
	}

	writer := bufio.NewWriter(conn)

	_, err = fmt.Fprintf(writer, "POST %s HTTP/1.1\r\nHost: %s\r\n%sContent-Length: %d\r\n\r\n%s", path, host, more, length, strings.Repeat("x", sent))
	if err = errors.Join(err, writer.Flush()); err != nil {
		t.Logf("the server did not want to have all of it: %v", err)
	}

	return conn
}

func hangUp(t *testing.T, conns []net.Conn) {
	t.Helper()

	for _, conn := range conns {
		if conn != nil {
			shut(t, conn)
		}
	}
}

func inbox(t *testing.T, running *server, owner *owner, name string) string {
	t.Helper()

	page := submit(t, owner.client, running.pages+"/inboxes", url.Values{nameKey: {name}, "provider": {"github"}, "secrets": {shared}}).body

	return running.address + regexp.MustCompile(`/in/[a-z0-9]+`).FindString(page)
}

func counted(statuses []int) map[int]int {
	counts := map[int]int{}
	for _, status := range statuses {
		counts[status]++
	}

	return counts
}

func allTaken(t *testing.T, what string, statuses []int) {
	t.Helper()

	counts := counted(statuses)
	t.Logf("%s: %v", what, counts)

	if counts[http.StatusOK] != len(statuses) {
		t.Errorf("%s: %v, want only 200", what, counts)
	}
}

// Whoever knows the address of one inbox sends bodies that never end.
func TestUnfinishedBodiesDoNotStopOtherInboxes(t *testing.T) {
	t.Parallel()

	coverage.Lock()
	defer coverage.Unlock()

	data := t.TempDir()
	running := serve(t, data)
	owner := settle(t, running, data)
	other := inbox(t, running, owner, "Other")

	sizes := slices.Repeat([]int{25<<20 - 1}, 5)
	for _, size := range []int{2 << 20, 512 << 10, 128 << 10, 32 << 10, 8 << 10, 2 << 10, 1 << 10, 512, 256} {
		sizes = append(sizes, size, size, size)
	}

	conns := make([]net.Conn, len(sizes))

	defer func() { hangUp(t, conns) }()

	// One after the other, so that the small ones fill what the large ones leave.
	for index, size := range sizes {
		conns[index] = begin(t, running, owner.path, "", size, size-1)

		time.Sleep(50 * time.Millisecond)
	}

	body := strings.Repeat("x", 10<<10)
	statuses := make([]int, 0, 60)

	for range cap(statuses) {
		statuses = append(statuses, post(t, other, signed(body), body))

		time.Sleep(50 * time.Millisecond)
	}

	allTaken(t, "another inbox", statuses)

	statuses = statuses[:0]
	for range 20 {
		statuses = append(statuses, post(t, running.address+owner.path, "", body))
	}

	allTaken(t, "the same inbox after three seconds", statuses)
	running.stop(t)
}

// Whoever knows the address of an inbox sends junk to it, as fast as four connections allow.
func TestJunkDoesNotStopSignedWebhooks(t *testing.T) {
	t.Parallel()

	coverage.Lock()
	defer coverage.Unlock()

	data := t.TempDir()
	running := serve(t, data)
	owner := settle(t, running, data)
	address := inbox(t, running, owner, "Signed")

	done := make(chan struct{})

	var (
		junk  sync.WaitGroup
		mutex sync.Mutex
		sent  int
	)

	for range 4 {
		junk.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}

				post(t, address, "sha256=00", "x")
				mutex.Lock()
				sent++
				mutex.Unlock()
			}
		})
	}

	wait(t, "more junk than the limit allows at once", func() bool {
		mutex.Lock()
		defer mutex.Unlock()

		return sent > 1500
	})

	statuses := make([]int, 0, 60)
	for range cap(statuses) {
		statuses = append(statuses, post(t, address, signed("x"), "x"))
	}

	close(done)
	junk.Wait()
	allTaken(t, "signed ones", statuses)
	running.stop(t)
}

// flood opens so many connections a second, and each sends a head and one byte. It goes on until it is stopped.
func flood(t *testing.T, running *server, path, more string, perSecond int) (stop func()) {
	t.Helper()

	done := make(chan struct{})

	var (
		work  sync.WaitGroup
		mutex sync.Mutex
		conns []net.Conn
	)

	work.Go(func() {
		ticker := time.NewTicker(time.Second / time.Duration(perSecond))
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
			case <-done:
				return
			}

			work.Go(func() {
				conn := begin(t, running, path, more, 1000, 1)

				mutex.Lock()
				defer mutex.Unlock()

				conns = append(conns, conn)
			})
		}
	})

	return func() {
		close(done)
		work.Wait()
		hangUp(t, conns)
	}
}

func TestStrangersDoNotStopAProgramThatListens(t *testing.T) {
	t.Parallel()

	coverage.Lock()
	defer coverage.Unlock()

	data := t.TempDir()
	running := serve(t, data)
	owner := settle(t, running, data)

	arrived := make(chan string, 100)
	app := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		check(t, err)

		arrived <- string(body)
	}))
	t.Cleanup(app.Close)

	submit(t, owner.client, running.pages+"/inboxes/1/targets", url.Values{nameKey: {"Laptop"}, "kind": {"connection"}})

	page := submit(t, owner.client, running.pages+"/targets/1/token", nil).body
	token := regexp.MustCompile(`id="token-text">([^<]+)<`).FindStringSubmatch(page)[1]

	listening := exec.CommandContext(t.Context(), build(t), waiting, "--server", running.address, app.URL)
	listening.Env = append(os.Environ(), "HOOKHOLD_TOKEN="+token)
	prepare(listening)
	check(t, listening.Start())

	calm := flood(t, running, "/link/next", "", 200)

	time.Sleep(6 * time.Second)

	times := make([]time.Duration, 0, 20)

	for number := range cap(times) {
		body := strconv.Itoa(number)
		started := time.Now()

		if status := post(t, running.address+owner.path, "", body); status != http.StatusOK {
			t.Errorf("status = %d", status)
		}

		for got := ""; got != body; {
			select {
			case got = <-arrived:
			case <-time.After(patience):
				t.Fatal("a webhook did not reach the program")
			}
		}

		times = append(times, time.Since(started))

		time.Sleep(200 * time.Millisecond)
	}

	calm()

	slices.Sort(times)
	t.Logf("from the sender to the program: median %v, longest %v", times[len(times)/2], times[len(times)-1])

	if times[len(times)-1] > 5*time.Second {
		t.Error("strangers held up the program")
	}

	check(t, interrupt(listening.Process))

	if err := listening.Wait(); err != nil {
		t.Logf("listen: %v", err)
	}

	running.stop(t)
}

func TestSlowLoginsDoNotLockOutTheOwner(t *testing.T) {
	t.Parallel()

	coverage.Lock()
	defer coverage.Unlock()

	data := t.TempDir()
	running := serve(t, data)
	owner := settle(t, running, data)
	calm := flood(t, running, "/login", "Content-Type: application/x-www-form-urlencoded\r\n", 200)

	time.Sleep(6 * time.Second)

	statuses := make([]int, 0, 60)
	for range cap(statuses) {
		statuses = append(statuses, get(t, owner.client, running.pages+"/").status)

		time.Sleep(50 * time.Millisecond)
	}

	calm()
	allTaken(t, "pages of the owner", statuses)
	running.stop(t)
}
