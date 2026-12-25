package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/umpty/hookhold/internal/assert"
	"github.com/umpty/hookhold/internal/server"
	"github.com/umpty/hookhold/internal/signature"
	"github.com/umpty/hookhold/internal/store"
)

const patience = time.Minute

type output struct {
	mutex sync.Mutex
	text  bytes.Buffer
}

func (o *output) Write(data []byte) (int, error) {
	o.mutex.Lock()
	defer o.mutex.Unlock()

	return o.text.Write(data) //nolint:wrapcheck // it never fails
}

func (o *output) String() string {
	o.mutex.Lock()
	defer o.mutex.Unlock()

	return o.text.String()
}

// addresses returns where the server listens, once it says so.
func (o *output) addresses(t *testing.T, count int) []string {
	t.Helper()

	for deadline := time.Now().Add(patience); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		var found []string

		for line := range strings.Lines(o.String()) {
			var entry struct {
				Message string `json:"msg"`
				Address string `json:"address"`
			}

			if json.Unmarshal([]byte(line), &entry) == nil && entry.Message == "listening" {
				found = append(found, "http://"+entry.Address)
			}
		}

		if len(found) == count {
			return found
		}
	}

	t.Fatalf("the server does not listen: %s", o)

	return nil
}

func run(t *testing.T, changes ...string) (log *output, stop func()) {
	t.Helper()

	settings := assert.Must(parse(append(changes, "listen=127.0.0.1:0", "data="+t.TempDir())...))(t)
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	log = &output{}

	var work sync.WaitGroup

	work.Go(func() {
		assert.OK(t, server.Run(ctx, settings, "v1", slog.New(slog.NewJSONHandler(log, nil)), io.Discard))
	})

	stop = sync.OnceFunc(func() {
		cancel()
		work.Wait()
	})
	t.Cleanup(stop)

	return log, stop
}

func answers(t *testing.T, address string) (status int, body string) {
	t.Helper()

	request := assert.Must(http.NewRequestWithContext(t.Context(), http.MethodGet, address, http.NoBody))(t)

	response, err := http.DefaultClient.Do(request)
	assert.OK(t, err)

	content, err := io.ReadAll(response.Body)
	assert.OK(t, errors.Join(err, response.Body.Close()))

	return response.StatusCode, string(content)
}

func TestServesUntilItIsStopped(t *testing.T) {
	t.Parallel()

	log, stop := run(t, "min-free=1M")
	address := log.addresses(t, 1)[0]

	for path, want := range map[string]int{
		"/healthz": http.StatusOK, "/readyz": http.StatusOK, "/setup": http.StatusOK, "/in/unknown": http.StatusNotFound, "//in/unknown/../x": http.StatusNotFound,
	} {
		status, _ := answers(t, address+path)
		assert.Equal(t, path, status, want)
	}

	stop()
	assert.Lacks(t, log.String(), "ERROR")
}

func TestListensTwice(t *testing.T) {
	t.Parallel()

	log, _ := run(t, "min-free=1M", "admin-listen=127.0.0.1:0")
	addresses := log.addresses(t, 2)

	public, _ := answers(t, addresses[0]+"/setup")
	pages, _ := answers(t, addresses[1]+"/setup")
	assert.Equal(t, "pages on both", []int{public, pages}, []int{http.StatusNotFound, http.StatusOK})
}

func TestIsNotReadyWhenFull(t *testing.T) {
	t.Parallel()

	log, _ := run(t, "max-storage=1")
	status, body := answers(t, log.addresses(t, 1)[0]+"/readyz")
	assert.Equal(t, "status", status, http.StatusServiceUnavailable)
	assert.Contains(t, body, "the storage is full")
}

func TestDeletesWhatIsOld(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	opened := assert.Must(store.Open(t.Context(), store.Options{Directory: directory}))(t)
	inbox := assert.Must(opened.CreateInbox(t.Context(), "Shop", signature.Scheme{}))(t)

	uids := make([]string, 0, 2)

	for _, age := range []time.Duration{2 * time.Hour, 0} {
		uids = append(uids, assert.Must(opened.Add(&store.Arrival{InboxID: inbox.ID, ReceivedAt: time.Now().Add(-age)}))(t))
	}

	assert.OK(t, opened.Close())

	settings := assert.Must(parse("listen=127.0.0.1:0", "data="+directory, "keep=1h"))(t)
	settings.CleanEvery = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))

	var work sync.WaitGroup

	work.Go(func() { assert.OK(t, server.Run(ctx, settings, "v1", slog.New(slog.DiscardHandler), io.Discard)) })
	t.Cleanup(cancel)

	// The database of the server is only opened when the server made it ready.
	time.Sleep(100 * time.Millisecond)

	beside := assert.Must(store.Open(t.Context(), store.Options{Directory: directory, Beside: true}))(t)

	for deadline := time.Now().Add(patience); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, err := beside.Request(t.Context(), uids[0]); errors.Is(err, store.ErrNotFound) {
			break
		}
	}

	_, err := beside.Request(t.Context(), uids[0])
	assert.Is(t, "the old one", err, store.ErrNotFound)
	assert.Must(beside.Request(t.Context(), uids[1]))(t)
	assert.Close(t, beside)
	cancel()
	work.Wait()
}

func TestSaysWhatKeepsItFromStarting(t *testing.T) {
	t.Parallel()

	taken, _ := run(t, "min-free=1M")
	port := strings.TrimPrefix(taken.addresses(t, 1)[0], "http://")

	for _, change := range []string{"listen=" + port, "admin-listen=" + port} {
		settings := assert.Must(parse(change, "data="+t.TempDir()))(t)
		if change != "listen="+port {
			settings.Listen = "127.0.0.1:0"
		}

		err := server.Run(t.Context(), settings, "v1", slog.New(slog.DiscardHandler), io.Discard)
		assert.True(t, "the port is taken", err != nil && strings.HasPrefix(err.Error(), "listen: "))
	}
}
