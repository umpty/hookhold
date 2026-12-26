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
	"runtime"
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

	return deliverFrom(t, address, signature, "", strings.NewReader(body), len(body))
}

// deliverFrom sends a body as fast as a reader gives it. The server believes what this machine says about the sender.
func deliverFrom(t *testing.T, address, signature, from string, body io.Reader, size int) answer {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, address, body)
	check(t, err)

	request.Close = true
	request.ContentLength = int64(size)
	request.Header.Set("X-Hub-Signature-256", signature)

	if from != "" {
		request.Header.Set("X-Forwarded-For", from)
	}

	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Logf("no answer: %v", err)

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
		shut(t, conn)

		return nil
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
	t.Logf("%s: %d of %d got 200", what, counts[http.StatusOK], len(statuses))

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

// storm opens many connections, again and again, that send the start of a request and then nothing.
type storm struct {
	count int
	every time.Duration
}

// rage goes on until it is stopped, and then tells how many connections there were and how many got a 200.
func (s storm) rage(t *testing.T, running *server, path string) (stop func() (opened, taken, perSecond int)) {
	t.Helper()

	var (
		work   sync.WaitGroup
		mutex  sync.Mutex
		opened int
		taken  int
	)

	began := time.Now()

	done := make(chan struct{})
	one := func() {
		conn := begin(t, running, path, "X-Hub-Signature-256: sha256=00\r\n", 1000, 1)
		if conn == nil {
			return
		}

		status := outcome(t, conn, done)

		mutex.Lock()
		defer mutex.Unlock()

		opened++

		if status == "200" {
			taken++
		}
	}

	work.Go(func() {
		ticker := time.NewTicker(s.every)
		defer ticker.Stop()

		// A machine that is busy misses some ticks, and makes up for them.
		for launched := 0; ; {
			for due := s.count * int(1+time.Since(began)/s.every); launched < due; launched++ {
				work.Go(one)
			}

			select {
			case <-ticker.C:
			case <-done:
				return
			}
		}
	})

	return func() (int, int, int) {
		perSecond := func(count int) int { return int(float64(count) / time.Since(began).Seconds()) }

		close(done)
		work.Wait()

		return opened, taken, perSecond(opened)
	}
}

// outcome waits for an answer, for the end of the connection or for the end of the test, and closes the connection.
func outcome(t *testing.T, conn net.Conn, done <-chan struct{}) (status string) {
	t.Helper()

	over := make(chan struct{})
	defer close(over)

	go func() {
		select {
		case <-done:
		case <-over:
		}

		shut(t, conn)
	}()

	// Without this the machine would run out of ports. It fails when the server closed the connection already.
	if own, ok := conn.(*net.TCPConn); ok && own.SetLinger(0) != nil {
		return ""
	}

	start := make([]byte, len("HTTP/1.1 200"))
	if _, err := io.ReadFull(conn, start); err != nil {
		return ""
	}

	return string(start[len("HTTP/1.1 "):])
}

// Whoever knows the address of an inbox opens connections to it that never finish, next to a sender who signs.
func TestStalledConnectionsDoNotStopSignedWebhooks(t *testing.T) {
	t.Parallel()

	if runtime.GOOS != "linux" {
		t.Skip("other systems refuse connections by themselves when so many come at once")
	}

	for _, test := range []struct {
		name  string
		storm storm
	}{
		{"512 at once each 1.05 seconds", storm{512, 1050 * time.Millisecond}},
		{"800 a second", storm{8, 10 * time.Millisecond}},
		{"1500 a second", storm{15, 10 * time.Millisecond}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			coverage.Lock()
			defer coverage.Unlock()

			data := t.TempDir()
			running := serve(t, data)
			owner := settle(t, running, data)
			address := inbox(t, running, owner, "Signed")
			stop := test.storm.rage(t, running, strings.TrimPrefix(address, running.address))

			time.Sleep(time.Second)

			statuses := make([]int, 0, 100)

			for number := range cap(statuses) {
				body := strings.Repeat(strconv.Itoa(number), 100)
				statuses = append(statuses, post(t, address, signed(body), body))

				time.Sleep(50 * time.Millisecond)
			}

			opened, taken, perSecond := stop()
			t.Logf("%s, stalled ones: %d of %d got 200, %d a second", test.name, taken, opened, perSecond)
			allTaken(t, test.name+", signed ones", statuses)
			running.stop(t)
		})
	}
}

// slow gives a text at a certain speed.
type slow struct {
	io.Reader

	perSecond int
}

func (s slow) Read(into []byte) (int, error) {
	count, err := s.Reader.Read(into[:min(len(into), s.perSecond/50)])

	time.Sleep(time.Second * time.Duration(count) / time.Duration(s.perSecond))

	return count, err //nolint:wrapcheck // it is only passed on
}

// stall sends bodies of 24 MB without their last byte, 16 MB a second in all.
func stall(t *testing.T, running *server, path, from string) (stop func()) {
	t.Helper()

	const size = 24 << 20

	var work sync.WaitGroup

	done := make(chan struct{})
	one := func() {
		conn := begin(t, running, path, "X-Forwarded-For: "+from+"\r\n", size, 0)
		if conn == nil {
			return
		}

		go func() {
			<-done
			shut(t, conn)
		}()

		if _, err := io.Copy(conn, slow{strings.NewReader(strings.Repeat("x", size-1)), 16 << 20}); err != nil {
			return
		}

		<-done
	}

	work.Go(func() {
		for {
			work.Go(one)

			select {
			case <-time.After(1500 * time.Millisecond):
			case <-done:
				return
			}
		}
	})

	return func() {
		close(done)
		work.Wait()
	}
}

func together(count int, send func() int) []int {
	var work sync.WaitGroup

	statuses := make([]int, count)
	for index := range statuses {
		work.Go(func() { statuses[index] = send() })
	}

	work.Wait()

	return statuses
}

const (
	stranger = "192.0.2.66"
	provider = "192.0.2.7"
)

func TestStalledBodiesDoNotStopLargeOnes(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name                   string
		from                   string
		count, size, perSecond int
	}{
		{"4 slow ones", provider, 4, 8 << 20, 1 << 20},
		{"a slow one from the same address", stranger, 1, 8 << 20, 1 << 20},
		{"50 in parallel", provider, 50, 2 << 20, 4 << 20},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			coverage.Lock()
			defer coverage.Unlock()

			data := t.TempDir()
			running := serve(t, data)
			owner := settle(t, running, data)
			address := inbox(t, running, owner, "Signed")
			stop := stall(t, running, strings.TrimPrefix(address, running.address), stranger)

			time.Sleep(4 * time.Second)

			body := strings.Repeat("x", test.size)
			signature := signed(body)

			allTaken(t, test.name+", signed ones next to stalled bodies", together(test.count, func() int {
				return deliverFrom(t, address, signature, test.from, slow{strings.NewReader(body), test.perSecond}, test.size).status
			}))
			stop()
			running.stop(t)
		})
	}
}
