package main_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The tests here know the program only from outside. If they imported a package of it,
// Go would not count what the built program covers.

const (
	patience = 2 * time.Minute
	phrase   = "a quiet lamp in june"
	serving  = "serve"
	waiting  = "listen"
	changing = "password"
	dataFlag = "--data"
	portFlag = "--listen"
	program  = "http://localhost"
	nameKey  = "name"
)

// One program at a time: they all write their coverage to the same file, and two at once get in each other's way.
//
//nolint:gochecknoglobals // it guards a directory that all tests share
var coverage sync.Mutex

func TestAnswersArguments(t *testing.T) {
	t.Parallel()

	binary := build(t)

	for _, test := range []struct {
		name        string
		arguments   []string
		environment []string
		code        int
		stdout      string
		stderr      string
	}{
		{name: "nothing", stdout: "hookhold serve"},
		{name: "help", arguments: []string{"--help"}, stdout: "Exit codes: 0 success, 1 failure, 2 wrong usage"},
		{name: "short help", arguments: []string{"-h"}, stdout: "Usage:"},
		{name: "help of a command", arguments: []string{serving, "--help"}, stdout: "HOOKHOLD_LISTEN"},
		{name: "version", arguments: []string{"--version"}, stdout: "hookhold "},
		{name: "completion", arguments: []string{"completion", "bash"}, stdout: "hookhold"},
		{name: "unknown option", arguments: []string{"--unknown"}, code: 2, stderr: "usage: hookhold"},
		{name: "unknown command", arguments: []string{"unknown"}, code: 2, stderr: `unknown command "unknown"`},
		{name: "nearly a command", arguments: []string{"serv"}, code: 2, stderr: "did you mean serve"},
		{name: "argument too many", arguments: []string{serving, "x"}, code: 2, stderr: "usage: hookhold serve"},
		{name: "bad setting", arguments: []string{serving, "--rate", "0"}, code: 2, stderr: `--rate "0" is out of range`},
		{name: "bad variable", arguments: []string{serving}, environment: []string{"HOOKHOLD_KEEP=x"}, code: 2, stderr: `--keep "x" needs a time`},
		{name: "listen without a server", arguments: []string{waiting, program}, code: 2, stderr: "needs the address of the server"},
		{name: "listen without a target", arguments: []string{waiting}, code: 2, stderr: "usage: hookhold listen <address>"},
		{name: "listen to nothing", arguments: []string{waiting, "localhost:3000"}, code: 2, stderr: "needs an address"},
		{
			name: "listen without a token", arguments: []string{waiting, program}, environment: []string{"HOOKHOLD_SERVER=https://x.example"},
			code: 2, stderr: "needs a token",
		},
		{
			name: "listen in the open", arguments: []string{waiting, program, "--server", "http://x.example"},
			environment: []string{"HOOKHOLD_TOKEN=x"}, code: 2, stderr: "over plain HTTP",
		},
		{name: "no token file", arguments: []string{waiting, program, "--server", "https://x.example", "--token-file", "/nothing"}, code: 1, stderr: "token:"},
		{name: "password without data", arguments: []string{changing, dataFlag, t.TempDir()}, code: 1, stderr: "there is no data in this directory"},
		{name: "backup of nothing", arguments: []string{"backup", "x", dataFlag, t.TempDir()}, code: 1, stderr: "there is no data in this directory"},
		{name: "backup to nowhere", arguments: []string{"backup"}, code: 2, stderr: "usage: hookhold backup <file>"},
		{name: "health of nothing", arguments: []string{"health", portFlag, "127.0.0.1:1"}, code: 1, stderr: "refused"},
		{name: "health of nonsense", arguments: []string{"health", portFlag, "x"}, code: 2, stderr: portFlag},
		{name: "no such address", arguments: []string{serving, portFlag, "192.0.2.1:1", dataFlag, t.TempDir()}, code: 1, stderr: "listen"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var stdout, stderr strings.Builder

			command := exec.CommandContext(t.Context(), binary, test.arguments...)
			command.Env = append(os.Environ(), test.environment...)
			command.Stdout = &stdout
			command.Stderr = &stderr

			if got := exitCode(t, run(command)); got != test.code {
				t.Errorf("exit code = %d, want %d", got, test.code)
			}

			expect(t, "stdout", stdout.String(), test.stdout)

			if test.stderr == "" && stderr.Len() > 0 {
				t.Errorf("stderr = %q, want nothing", stderr.String())
			}

			expect(t, "stderr", stderr.String(), test.stderr)
		})
	}
}

func TestFailsWhenOutputCannotBeWritten(t *testing.T) {
	t.Parallel()

	readOnly, err := os.Open(os.DevNull)
	check(t, err)

	defer shut(t, readOnly)

	command := exec.CommandContext(t.Context(), build(t), "--version")
	command.Stdout = readOnly

	if got := exitCode(t, run(command)); got != 1 {
		t.Errorf("exit code = %d, want 1", got)
	}
}

func TestStopsQuietlyWhenOutputIsClosed(t *testing.T) {
	t.Parallel()

	reader, writer, err := os.Pipe()
	check(t, err)
	check(t, reader.Close())

	defer shut(t, writer)

	var stderr strings.Builder

	command := exec.CommandContext(t.Context(), build(t), "--help")
	command.Stdout = writer
	command.Stderr = &stderr

	err = run(command)
	if runtime.GOOS == "windows" {
		check(t, err)
	} else if !killedBy(err, syscall.SIGPIPE) {
		t.Errorf("run: %v, want %v", err, syscall.SIGPIPE)
	}

	if stderr.Len() > 0 {
		t.Errorf("stderr = %q, want nothing", stderr.String())
	}
}

type server struct {
	command *exec.Cmd
	address string
	pages   string
	notes   *notes
	done    chan error
	ended   bool
}

type notes struct {
	mutex sync.Mutex
	text  bytes.Buffer
}

func (n *notes) Write(data []byte) (int, error) {
	n.mutex.Lock()
	defer n.mutex.Unlock()

	return n.text.Write(data) //nolint:wrapcheck // it never fails
}

func (n *notes) String() string {
	n.mutex.Lock()
	defer n.mutex.Unlock()

	return n.text.String()
}

// owner is somebody who chose a password and made an inbox.
type owner struct {
	client *http.Client
	data   string
	path   string
}

// serve starts a server and waits until it listens. The caller holds the lock on the coverage.
func serve(t *testing.T, data string, arguments ...string) *server {
	t.Helper()

	//nolint:gosec // it runs the program that was built here
	command := exec.CommandContext(context.WithoutCancel(t.Context()), build(t),
		append([]string{serving, portFlag, "127.0.0.1:0", dataFlag, data, "--min-free", "1M"}, arguments...)...)
	running := &server{command: command, notes: &notes{}, done: make(chan error, 1)}
	command.Stderr = running.notes

	prepare(command)

	stdout, err := command.StdoutPipe()
	check(t, err)
	check(t, command.Start())

	var addresses []string

	scanner := bufio.NewScanner(stdout)
	wanted := 1 + strings.Count(strings.Join(arguments, " "), "--admin-listen")

	for len(addresses) < wanted && scanner.Scan() {
		var line struct {
			Message string `json:"msg"`
			Address string `json:"address"`
		}

		check(t, json.Unmarshal(scanner.Bytes(), &line))

		if line.Message == "listening" {
			addresses = append(addresses, "http://"+line.Address)
		}
	}

	if len(addresses) < wanted {
		t.Fatalf("the server does not listen: %v %s", command.Wait(), running.notes)
	}

	running.address, running.pages = addresses[0], addresses[wanted-1]

	go func() {
		_, err := io.Copy(io.Discard, stdout)
		running.done <- errors.Join(err, command.Wait())
	}()

	t.Cleanup(func() {
		if !running.ended {
			running.kill(t)
		}
	})

	return running
}

func (s *server) kill(t *testing.T) {
	t.Helper()
	check(t, s.command.Process.Kill())

	s.ended = true

	if err := <-s.done; err == nil {
		t.Error("the server ended by itself")
	}
}

func (s *server) stop(t *testing.T) {
	t.Helper()

	check(t, interrupt(s.command.Process))

	s.ended = true

	if err := <-s.done; err != nil {
		t.Errorf("stop: %v\n%s", err, s.notes)
	}
}

type answer struct {
	status int
	body   string
	uid    string
}

// call sends a request. It returns an error when there was no complete answer.
func call(t *testing.T, client *http.Client, method, address, kind, body string) (answer, error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, method, address, strings.NewReader(body))
	check(t, err)

	if kind != "" {
		request.Header.Set("Content-Type", kind)
	}

	response, err := client.Do(request)
	if err != nil {
		return answer{}, err //nolint:wrapcheck // the callers only look whether it is there
	}

	content, err := io.ReadAll(response.Body)

	return answer{response.StatusCode, string(content), response.Header.Get("Hookhold-Id")}, errors.Join(err, response.Body.Close())
}

func get(t *testing.T, client *http.Client, address string) answer {
	t.Helper()

	got, err := call(t, client, http.MethodGet, address, "", "")
	check(t, err)

	return got
}

func submit(t *testing.T, client *http.Client, address string, fields url.Values) answer {
	t.Helper()

	got, err := call(t, client, http.MethodPost, address, "application/x-www-form-urlencoded", fields.Encode())
	check(t, err)

	if got.status != http.StatusOK {
		t.Fatalf("%s: %d %s", address, got.status, got.body)
	}

	return got
}

// settle does what somebody does in the first minute: choose a password and make an inbox.
func settle(t *testing.T, running *server, data string) *owner {
	t.Helper()

	jar, err := cookiejar.New(nil)
	check(t, err)

	owner := &owner{client: &http.Client{Jar: jar}, data: data}
	pattern := regexp.MustCompile(`Choose a password at (\S+)\nSetup code: (\S+)\n`)
	wait(t, "a setup code", func() bool { return pattern.MatchString(running.notes.String()) })

	code := pattern.FindStringSubmatch(running.notes.String())[2]
	submit(t, owner.client, running.pages+"/setup", url.Values{"code": {code}, changing: {phrase}})

	page := submit(t, owner.client, running.pages+"/inboxes", url.Values{nameKey: {"Shop"}}).body

	owner.path = regexp.MustCompile(`/in/[a-z0-9]+`).FindString(page)
	if owner.path == "" {
		t.Fatalf("no address on the page: %s", page)
	}

	return owner
}

func (s *server) send(t *testing.T, owner *owner, path, body string) (uid string, err error) {
	t.Helper()

	got, err := call(t, http.DefaultClient, http.MethodPost, s.address+owner.path+path, "", body)
	if err != nil {
		return "", err
	}

	if got.status != http.StatusOK || got.uid == "" {
		return "", fmt.Errorf("status %d", got.status) //nolint:err113 // the callers only look whether it is there
	}

	return got.uid, nil
}

type ledger struct {
	mutex  sync.Mutex
	bodies map[string]string
}

func (l *ledger) add(uid, body string) int {
	l.mutex.Lock()
	defer l.mutex.Unlock()

	l.bodies[uid] = body

	return len(l.bodies)
}

func TestLosesNothingWhenItIsKilled(t *testing.T) {
	t.Parallel()

	const senders = 12

	rounds := 8
	if text := os.Getenv("HOOKHOLD_KILLS"); text != "" {
		number, err := strconv.Atoi(text)
		check(t, err)

		rounds = number
	}

	coverage.Lock()
	defer coverage.Unlock()

	data := t.TempDir()
	confirmed := &ledger{bodies: map[string]string{}}
	running := serve(t, data, "--rate", "100000")
	owner := settle(t, running, data)

	for round := range rounds {
		enough := make(chan struct{})
		target := len(confirmed.bodies) + 20 + rand.IntN(200) //nolint:gosec // it only spreads the moments

		var work sync.WaitGroup

		for sender := range senders {
			work.Go(func() {
				for number := 0; ; number++ {
					body := fmt.Sprintf("%d-%d-%d-%s", round, sender, number, strings.Repeat("x", number*997%30000))

					uid, err := running.send(t, owner, "", body)
					if err != nil {
						return
					}

					if confirmed.add(uid, body) == target {
						close(enough)
					}
				}
			})
		}

		<-enough
		running.kill(t)
		work.Wait()

		running = serve(t, data, "--rate", "100000")
	}

	for uid, body := range confirmed.bodies {
		if got := get(t, owner.client, running.pages+"/requests/"+uid+"/body"); got.status != http.StatusOK || got.body != body {
			t.Fatalf("a request that was confirmed is gone or changed: %d", got.status)
		}
	}

	running.stop(t)
	t.Logf("%d confirmed requests survived %d kills", len(confirmed.bodies), rounds)
}

func TestStopsInOrder(t *testing.T) {
	t.Parallel()

	coverage.Lock()
	defer coverage.Unlock()

	data := t.TempDir()
	running := serve(t, data)
	owner := settle(t, running, data)

	uid, err := running.send(t, owner, "/x", "hello")
	check(t, err)

	for path, want := range map[string]int{"/healthz": http.StatusOK, "/readyz": http.StatusOK, "/in/unknown": http.StatusNotFound} {
		if got := get(t, http.DefaultClient, running.address+path); got.status != want {
			t.Errorf("%s: %d, want %d", path, got.status, want)
		}
	}

	second := exec.CommandContext(t.Context(), build(t), serving, portFlag, "127.0.0.1:0", dataFlag, data)
	output, err := second.CombinedOutput()

	if exitCode(t, err) != 1 {
		t.Errorf("a second server: %v", err)
	}

	expect(t, "second server", string(output), "another hookhold is running")
	running.stop(t)

	running = serve(t, data)
	expect(t, "request", get(t, owner.client, running.pages+"/requests/"+uid).body, "hello")

	if strings.Contains(running.notes.String(), "Setup code") {
		t.Error("a server with a password prints a setup code")
	}

	running.stop(t)
}

func TestKeepsThePagesApart(t *testing.T) {
	t.Parallel()

	coverage.Lock()
	defer coverage.Unlock()

	data := t.TempDir()
	running := serve(t, data, "--admin-listen", "127.0.0.1:"+freePort(t))
	owner := settle(t, running, data)

	_, err := running.send(t, owner, "", "x")
	check(t, err)

	misplaced, err := call(t, http.DefaultClient, http.MethodPost, running.pages+owner.path, "", "x")
	check(t, err)

	if misplaced.uid != "" {
		t.Error("the listener of the pages takes webhooks")
	}

	for _, path := range []string{"/", "/setup", "/login", "/inboxes"} {
		if got := get(t, owner.client, running.address+path); got.status != http.StatusNotFound {
			t.Errorf("the public listener answers %d for %s", got.status, path)
		}
	}

	running.stop(t)
}

func TestPrintsTheAddressOfItsPages(t *testing.T) {
	t.Parallel()

	coverage.Lock()
	defer coverage.Unlock()

	port := freePort(t)
	running := serve(t, t.TempDir(), portFlag, "127.0.0.1:"+port)
	wait(t, "the address", func() bool {
		return strings.Contains(running.notes.String(), "Choose a password at http://127.0.0.1:"+port+"/setup\n")
	})
	expect(t, "page", get(t, http.DefaultClient, "http://127.0.0.1:"+port+"/setup").body, "Setup code")
	running.stop(t)
}

// The command and the token are taken from the page, so this also proves that what the page says works.
func TestPassesWebhooksOnToAProgram(t *testing.T) {
	t.Parallel()

	coverage.Lock()
	defer coverage.Unlock()

	data := t.TempDir()
	running := serve(t, data)
	owner := settle(t, running, data)
	submit(t, owner.client, running.pages+"/inboxes/1/targets", url.Values{nameKey: {"Laptop"}, "kind": {"connection"}})

	page := submit(t, owner.client, running.pages+"/targets/1/token", nil).body
	token := regexp.MustCompile(`id="token-text">([^<]+)<`).FindStringSubmatch(page)[1]
	words := strings.Fields(regexp.MustCompile(`id="command-text">([^<]+)<`).FindStringSubmatch(page)[1])

	got := make(chan string, 10)
	receiver := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		check(t, err)

		got <- request.RequestURI + " " + string(body)
	}))
	t.Cleanup(receiver.Close)

	words[len(words)-1] = receiver.URL + "/hooks"
	listening := exec.CommandContext(t.Context(), build(t), append(words[1:], "--append-path")...)
	output, printed := &notes{}, &notes{}
	listening.Env = append(os.Environ(), "HOOKHOLD_TOKEN="+token)
	listening.Stdout, listening.Stderr = printed, output
	prepare(listening)
	check(t, listening.Start())

	uid, err := running.send(t, owner, "/%1b%5b31m?token=geheim", "hello")
	check(t, err)

	wait(t, "a call", func() bool { return len(got) > 0 })

	if call := <-got; call != "/hooks/%1b%5b31m?token=geheim hello" {
		t.Errorf("the program got %q", call)
	}

	wait(t, "a line", func() bool { return strings.Contains(printed.String(), uid) })
	expect(t, "note", output.String(), "waiting for webhooks from "+running.address)
	expect(t, "line", printed.String(), "?... 200, ")

	if text := printed.String(); strings.Contains(text, "geheim") || strings.Contains(text, "\x1b") {
		t.Errorf("stdout = %q", text)
	}

	check(t, interrupt(listening.Process))

	if code := exitCode(t, listening.Wait()); code != 130 {
		t.Errorf("exit code = %d, want 130", code)
	}

	printsJSON(t, running, owner, words[1:], token)
	running.stop(t)
}

func printsJSON(t *testing.T, running *server, owner *owner, words []string, token string) {
	t.Helper()

	file := filepath.Join(t.TempDir(), "token")
	check(t, os.WriteFile(file, []byte(token+"\n"), 0o600))

	listening := exec.CommandContext(t.Context(), build(t), append(words, "--json", "--token-file", file)...)
	printed := &notes{}
	listening.Stdout = printed

	prepare(listening)
	check(t, listening.Start())

	uid, err := running.send(t, owner, "/x", "again")
	check(t, err)
	wait(t, "a line", func() bool { return strings.HasSuffix(printed.String(), "}\n") })

	var event map[string]any

	check(t, json.Unmarshal([]byte(printed.String()), &event))
	delete(event, "time")
	delete(event, "duration_ms")

	want := map[string]any{"id": uid, "method": http.MethodPost, "path": "/x", "status": 200.0, "error": "", "attempt": 1.0}
	if !maps.Equal(event, want) {
		t.Errorf("event = %v, want %v", event, want)
	}

	check(t, interrupt(listening.Process))
	exitCode(t, listening.Wait())
}

func TestTendsTheData(t *testing.T) {
	t.Parallel()

	coverage.Lock()
	defer coverage.Unlock()

	data := t.TempDir()
	running := serve(t, data)
	owner := settle(t, running, data)

	uid, err := running.send(t, owner, "", "hello")
	check(t, err)

	tool := func(input string, arguments ...string) (int, string) {
		t.Helper()

		command := exec.CommandContext(t.Context(), build(t), arguments...)
		command.Stdin = strings.NewReader(input)

		text, ended := command.CombinedOutput()

		return exitCode(t, ended), string(text)
	}

	expectTool := func(want int, text, input string, arguments ...string) {
		t.Helper()

		code, printed := tool(input, arguments...)
		if code != want || !strings.Contains(printed, text) || text == "" && printed != "" {
			t.Errorf("%s: %d %q, want %d %q", arguments[0], code, printed, want, text)
		}
	}

	expectTool(0, "", "", "health", portFlag, strings.TrimPrefix(running.address, "http://"))
	expectTool(1, "at least 15 characters", "short\n", changing, dataFlag, data)
	expectTool(2, "needs a password", "", changing, dataFlag, data)
	expectTool(0, "new password for "+data+", every browser is signed out", "another long phrase\n", changing, dataFlag, data)

	restored := t.TempDir()
	copied := filepath.Join(restored, "hookhold.db")
	expectTool(0, "", "", "backup", copied, dataFlag, data)
	expectTool(1, "exists already", "", "backup", copied, dataFlag, data)

	stream := exec.CommandContext(t.Context(), build(t), "backup", "-", dataFlag, data)
	whole, err := stream.Output()
	check(t, err)

	if want, err := os.ReadFile(copied); err != nil || !bytes.Equal(whole, want) { //nolint:gosec // the test made it
		t.Errorf("the backup on the standard output is another one: %d bytes, %v", len(whole), err)
	}

	leavesNothingBehind(t, data)

	if got := get(t, owner.client, running.pages+"/requests/"+uid); strings.Contains(got.body, "hello") {
		t.Error("a session survived the new password")
	}

	running.stop(t)

	running = serve(t, restored)
	submit(t, owner.client, running.pages+"/login", url.Values{changing: {"another long phrase"}})
	expect(t, "request", get(t, owner.client, running.pages+"/requests/"+uid).body, "hello")
	running.stop(t)
}

// The reader of a backup goes away. The copy holds every secret, so it must not stay.
func leavesNothingBehind(t *testing.T, data string) {
	t.Helper()

	reader, writer, err := os.Pipe()
	check(t, err)
	check(t, reader.Close())

	defer shut(t, writer)

	var stderr strings.Builder

	command := exec.CommandContext(t.Context(), build(t), "backup", "-", dataFlag, data)
	command.Stdout, command.Stderr = writer, &stderr

	if code := exitCode(t, command.Run()); code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}

	expect(t, "stderr", stderr.String(), "the backup is not complete")

	files, err := os.ReadDir(data)
	check(t, err)

	for _, file := range files {
		if !strings.HasPrefix(file.Name(), "hookhold.") {
			t.Errorf("left behind: %s", file.Name())
		}
	}
}

// Without a directory the command would make a new database in the usual place, and the password of the server would stay.
func TestRefusesAPasswordForAServerThatIsNotThere(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	command := exec.CommandContext(t.Context(), build(t), changing)
	command.Env = append(os.Environ(), "HOME="+home, "XDG_DATA_HOME="+home, "LOCALAPPDATA="+home, "HOOKHOLD_DATA=")
	command.Stdin = strings.NewReader("another long phrase\n")

	var stderr strings.Builder

	command.Stderr = &stderr

	if code := exitCode(t, run(command)); code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}

	expect(t, "stderr", stderr.String(), home)

	if made, err := os.ReadDir(home); err != nil || len(made) > 0 {
		t.Errorf("the command made %v %v", made, err)
	}
}

func freePort(t *testing.T) string {
	t.Helper()

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	check(t, err)

	_, port, err := net.SplitHostPort(listener.Addr().String())
	check(t, errors.Join(err, listener.Close()))

	return port
}

func wait(t *testing.T, what string, holds func() bool) {
	t.Helper()

	for deadline := time.Now().Add(patience); !holds(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited in vain for %s", what)
		}
	}
}

func check(t *testing.T, err error) {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}
}

func expect(t *testing.T, what, got, want string) {
	t.Helper()

	if !strings.Contains(got, want) {
		t.Errorf("%s = %q, want %q", what, got, want)
	}
}

func shut(t *testing.T, closer io.Closer) {
	t.Helper()

	if err := closer.Close(); err != nil {
		t.Errorf("close: %v", err)
	}
}

func run(command *exec.Cmd) error {
	coverage.Lock()
	defer coverage.Unlock()

	if err := command.Run(); err != nil {
		return fmt.Errorf("%s: %w", command.Path, err)
	}

	return nil
}

func exitCode(t *testing.T, err error) int {
	t.Helper()

	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode()
	}

	if err != nil {
		t.Fatalf("run: %v", err)
	}

	return 0
}

func killedBy(err error, signal syscall.Signal) bool {
	exit, found := errors.AsType[*exec.ExitError](err)
	if !found {
		return false
	}

	status, ok := exit.Sys().(syscall.WaitStatus)

	return ok && status.Signaled() && status.Signal() == signal
}

func build(t *testing.T) string {
	t.Helper()

	binary, err := built()
	check(t, err)

	return binary
}

func TestMain(m *testing.M) {
	m.Run()

	if binary, err := built(); err == nil {
		if err := os.RemoveAll(filepath.Dir(binary)); err != nil {
			panic(err)
		}
	}
}

//nolint:gochecknoglobals // the program is built once for all tests
var built = sync.OnceValues(func() (string, error) {
	directory, err := os.MkdirTemp("", "hookhold-test-")
	if err != nil {
		return "", fmt.Errorf("directory: %w", err)
	}

	binary := filepath.Join(directory, "hookhold")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}

	arguments := []string{"build", "-o", binary}
	if os.Getenv("GOCOVERDIR") != "" {
		arguments = append(arguments, "-cover", "-covermode=atomic")
	}

	if output, err := exec.CommandContext(context.Background(), "go", arguments...).CombinedOutput(); err != nil {
		return binary, fmt.Errorf("go build: %w: %s", err, output)
	}

	return binary, nil
})
