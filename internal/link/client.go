package link

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/umpty/hookhold/internal/forward"
	"github.com/umpty/hookhold/internal/store"
)

const (
	firstPause  = time.Second
	longPause   = 30 * time.Second
	reportFor   = leaseTime - 30*time.Second
	reportTime  = 30 * time.Second
	dialTime    = 10 * time.Second
	idleTime    = 90 * time.Second
	largestBody = 101 << 20
)

// The reasons to give up.
var (
	ErrToken  = errors.New("the server does not know this token")
	ErrServer = errors.New("this is not the address of a hookhold server")

	errAnswer = errors.New("the server sent something unexpected")
)

// Event is one webhook that was passed on, as the command prints it.
type Event struct {
	Time     time.Time `json:"time"`
	UID      string    `json:"id"`
	Method   string    `json:"method"`
	Path     string    `json:"path"`
	Attempt  int       `json:"attempt"`
	Status   int       `json:"status"`
	Error    string    `json:"error"`
	Duration int64     `json:"duration_ms"`
}

// Client gets webhooks from a server and passes them on to a program that only this machine can reach.
type Client struct {
	// Server is the public address of hookhold.
	Server *url.URL
	Token  string
	// Target is the address of the program.
	Target *url.URL
	// PassPath adds the path below the address of the inbox to the target.
	PassPath bool
	// SkipWaiting leaves out what came in before the start.
	SkipWaiting bool
	// Done is called for every webhook that was passed on, one at a time.
	Done func(Event)
	// Note is called with what the user should know meanwhile.
	Note func(string)

	link  *http.Client
	local *http.Client
}

// Run works until the context ends or the server refuses the token.
func (c *Client) Run(ctx context.Context) error {
	c.link = &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			DialContext:         (&net.Dialer{Timeout: dialTime}).DialContext,
			ForceAttemptHTTP2:   true,
			TLSHandshakeTimeout: dialTime,
			IdleConnTimeout:     idleTime,
		},
	}
	c.local = forward.Client(&net.Dialer{Timeout: dialTime})

	events := make(chan Event)

	var printing sync.WaitGroup

	printing.Go(func() {
		for event := range events {
			c.Done(event)
		}
	})

	err := c.connect(ctx, events)

	close(events)
	printing.Wait()

	return err
}

func (c *Client) connect(ctx context.Context, events chan<- Event) error {
	var work sync.WaitGroup

	defer work.Wait()

	free := make(chan struct{}, atOnce)
	pause := &pause{note: c.Note}

	if c.SkipWaiting {
		if err := c.repeat(ctx, pause, func() error { return c.post(ctx, skipPath, nil) }); err != nil {
			return err
		}
	}

	for {
		select {
		case free <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err() //nolint:wrapcheck // the caller looks for the signal
		}

		var delivery *store.Delivery

		err := c.repeat(ctx, pause, func() (err error) {
			delivery, err = c.ask(ctx)

			return err
		})
		if err != nil {
			return err
		}

		if delivery == nil {
			<-free

			continue
		}

		work.Go(func() {
			defer func() { <-free }()

			c.pass(ctx, delivery, events)
		})
	}
}

// pause waits longer after every failure and says so once.
type pause struct {
	note   func(string)
	length time.Duration
}

// repeat does something until it works, the context ends, or trying again makes no sense.
func (*Client) repeat(ctx context.Context, pause *pause, do func() error) error {
	for {
		err := do()

		switch {
		case ctx.Err() != nil:
			return ctx.Err() //nolint:wrapcheck // the caller looks for the signal
		case err == nil:
			if pause.length > 0 {
				pause.length = 0
				pause.note("connected again")
			}

			return nil
		case errors.Is(err, ErrToken), errors.Is(err, ErrServer):
			return err
		}

		if pause.length == 0 {
			pause.note("no connection, trying again: " + err.Error())
		}

		pause.length = min(max(2*pause.length, firstPause), longPause)

		if !sleep(ctx, pause.length) {
			return ctx.Err() //nolint:wrapcheck // the caller looks for the signal
		}
	}
}

func sleep(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()

	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func (c *Client) call(ctx context.Context, path string, body []byte) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.Server.String(), "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}

	request.Header.Set("Authorization", "Bearer "+c.Token)

	response, err := c.link.Do(request)
	if err != nil {
		return nil, errors.New(forward.Reason(err)) //nolint:err113 // it is only shown
	}

	switch response.StatusCode {
	case http.StatusOK, http.StatusNoContent, http.StatusGone:
		return response, nil
	case http.StatusUnauthorized:
		err = ErrToken
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusMovedPermanently, http.StatusFound, http.StatusPermanentRedirect, http.StatusTemporaryRedirect:
		err = ErrServer
	default:
		err = fmt.Errorf("%w: %s", errAnswer, response.Status)
	}

	return nil, errors.Join(err, response.Body.Close())
}

func (c *Client) post(ctx context.Context, path string, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, reportTime)
	defer cancel()

	response, err := c.call(ctx, path, body)
	if err != nil {
		return err
	}

	if err := response.Body.Close(); err != nil {
		return fmt.Errorf("answer: %w", err)
	}

	return nil
}

// ask gets the next webhook, or nothing when there was none for a while.
func (c *Client) ask(ctx context.Context) (delivery *store.Delivery, err error) {
	ctx, cancel := context.WithTimeout(ctx, waitTime+writeTime)
	defer cancel()

	response, err := c.call(ctx, NextPath, nil)
	if err != nil {
		return nil, err
	}

	defer func() { err = errors.Join(err, response.Body.Close()) }()

	if response.StatusCode == http.StatusNoContent {
		return nil, nil //nolint:nilnil // there is nothing, and that is fine
	}

	reader := bufio.NewReader(response.Body)

	line, err := readLine(reader)
	if err != nil {
		return nil, err
	}

	var message message

	if json.Unmarshal(line, &message) != nil || message.Size < 0 || message.Size > largestBody || message.UID == "" {
		return nil, ErrServer
	}

	body := make([]byte, message.Size)
	if _, err := io.ReadFull(reader, body); err != nil {
		return nil, fmt.Errorf("body: %w", err)
	}

	return &store.Delivery{
		ID: message.Delivery, UID: message.UID, Method: message.Method, Path: message.Path, ReceivedAt: message.ReceivedAt,
		Attempt: message.Attempt, Replay: message.Replay, Head: message.Head, Body: body,
	}, nil
}

func readLine(reader *bufio.Reader) ([]byte, error) {
	var read []byte

	for {
		part, err := reader.ReadSlice('\n')
		read = append(read, part...)

		if err == nil {
			return read, nil
		}

		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, fmt.Errorf("answer: %w", err)
		}

		if len(read) > headLimit {
			return nil, ErrServer
		}
	}
}

// pass hands a webhook to the program and reports the result. It finishes also when the user stops the command.
func (c *Client) pass(ctx context.Context, delivery *store.Delivery, events chan<- Event) {
	ctx = context.WithoutCancel(ctx)
	target := &store.Target{URL: c.Target.String(), PassPath: c.PassPath}
	attempt, after := forward.Send(ctx, c.local, target, delivery)

	report, err := json.Marshal(result{
		Delivery: delivery.ID, StartedAt: attempt.StartedAt, Duration: attempt.Duration.Milliseconds(), Status: attempt.Status,
		Error: attempt.Error, Answer: attempt.Answer, RetryAfter: after.Milliseconds(),
	})
	if err != nil {
		c.Note("a result is not readable: " + err.Error())

		return
	}

	events <- Event{
		Time: attempt.StartedAt, UID: delivery.UID, Method: delivery.Method, Path: delivery.Path, Attempt: delivery.Attempt,
		Status: attempt.Status, Error: attempt.Error, Duration: attempt.Duration.Milliseconds(),
	}

	ctx, cancel := context.WithTimeout(ctx, reportFor)
	defer cancel()

	quiet := &pause{note: func(string) {}}
	if err := c.repeat(ctx, quiet, func() error { return c.post(ctx, resultPath, report) }); err != nil {
		c.Note("the server did not get the result of " + delivery.UID + " and will send it again: " + err.Error())
	}
}
