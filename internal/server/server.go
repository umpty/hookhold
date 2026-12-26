// Package server puts the parts together, starts them and stops them in order.
package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/umpty/hookhold/internal/forward"
	"github.com/umpty/hookhold/internal/intake"
	"github.com/umpty/hookhold/internal/link"
	"github.com/umpty/hookhold/internal/share"
	"github.com/umpty/hookhold/internal/store"
	"github.com/umpty/hookhold/internal/web"
	"github.com/umpty/hookhold/internal/wire"
)

const (
	headTime   = 10 * time.Second
	idleTime   = 60 * time.Second
	writeTime  = 60 * time.Second
	stopTime   = 8 * time.Second
	readyTime  = 2 * time.Second
	headBytes  = 64 << 10
	pageTime   = 10 * time.Second
	restTime   = time.Second
	pageBytes  = 64 << 10
	pageShare  = 8
	codeLength = 12
	bodyTime   = 60 * time.Second
	waitTime   = 30 * time.Second
	bodySpeed  = 32 << 10
	smallBody  = 16 << 10
	leastBody  = 128 << 10
	leastRest  = 32 << 20
	inAll      = 4
	inInbox    = 3
	forVisitor = 2
	// strangerBytes is more than the form to sign in needs.
	strangerBytes = 8 << 10
)

// Server is a running hookhold.
type Server struct {
	settings *Settings
	version  string
	log      *slog.Logger
	notes    io.Writer
	now      func() time.Time

	store  *store.Store
	intake *intake.Intake
	hub    *link.Hub
	web    *web.Web

	draining chan struct{}
}

// Run serves until the context ends. Notes for the person who starts it go to the writer.
func Run(ctx context.Context, settings *Settings, version string, log *slog.Logger, notes io.Writer) error {
	server := &Server{
		settings: settings, version: version, log: log, notes: notes, now: time.Now, draining: make(chan struct{}),
	}

	opened, err := store.Open(ctx, store.Options{
		Directory: settings.Data, MaxStorage: settings.MaxStorage, MinFree: settings.MinFree, Now: server.now,
	})
	if err != nil {
		return fmt.Errorf("%s: %w", settings.Data, err)
	}

	server.store = opened

	return errors.Join(server.run(ctx), opened.Close())
}

func (s *Server) run(ctx context.Context) error {
	code, err := s.setupCode(ctx)
	if err != nil {
		return err
	}

	listeners, err := s.bind(ctx)
	if err != nil {
		return err
	}

	s.intake = intake.New(s.store, &intake.Limits{Body: s.settings.MaxBody, Rate: s.settings.Rate, Share: s.bodies()}, s.log, s.now)

	s.hub = link.NewHub(s.store, s.log, s.now)

	s.web, err = web.New(s.store, &web.Options{
		URL: s.settings.Admin, Public: s.settings.Public, Keep: s.settings.Keep, Version: s.version, SetupCode: code,
		Log: s.log, Now: s.now, Connected: s.hub.Connected,
	})
	if err != nil {
		return fmt.Errorf("pages: %w", err)
	}

	s.greet(code, listeners)

	return s.serve(ctx, s.servers(listeners))
}

// bodies says how much webhooks may take while they arrive. One visitor gets a half and one inbox three quarters, and
// what is left each time has room for one of the largest.
func (s *Server) bodies() share.Limits {
	largest := max(leastRest, s.settings.MaxBody+smallBody)

	return share.Limits{
		Small: smallBody, Least: leastBody, Memory: largest * inAll, Each: largest * inInbox, Visitor: largest * forVisitor,
		Time: bodyTime, Wait: waitTime, Start: pageTime, Speed: bodySpeed, Pause: time.Second,
	}
}

type listening struct {
	server   *http.Server
	listener net.Listener
}

// bind takes the ports. When the system chose one, the addresses that are shown get it too.
func (s *Server) bind(ctx context.Context) ([]net.Listener, error) {
	var config net.ListenConfig

	public, err := config.Listen(ctx, "tcp", s.settings.Listen)
	if err != nil {
		return nil, fmt.Errorf("listen: %w", err)
	}

	s.settings.Public = withPort(s.settings.Public, public)

	if s.settings.AdminListen == "" {
		s.settings.Admin = withPort(s.settings.Admin, public)

		return []net.Listener{public}, nil
	}

	pages, err := config.Listen(ctx, "tcp", s.settings.AdminListen)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("listen: %w", err), public.Close())
	}

	s.settings.Admin = withPort(s.settings.Admin, pages)

	return []net.Listener{public, pages}, nil
}

func withPort(address *url.URL, listener net.Listener) *url.URL {
	bound, ok := listener.Addr().(*net.TCPAddr)
	if !ok || address.Port() != "0" {
		return address
	}

	return &url.URL{Scheme: address.Scheme, Host: net.JoinHostPort(address.Hostname(), strconv.Itoa(bound.Port))}
}

func (s *Server) servers(listeners []net.Listener) []listening {
	if len(listeners) == 1 {
		return []listening{s.server(listeners[0], s.route(s.health(s.orderly(s.web.Knows, s.web))))}
	}

	return []listening{s.server(listeners[0], s.route(s.health(http.NotFoundHandler()))), s.server(listeners[1], s.health(s.orderly(s.web.Knows, s.web)))}
}

func (s *Server) server(listener net.Listener, handler http.Handler) listening {
	return listening{
		listener: wire.Listen(listener, s.settings.Connections),
		server: &http.Server{
			Handler:           wire.Keep(s.prompt(handler)),
			ConnContext:       wire.Context,
			ConnState:         wire.State,
			ReadHeaderTimeout: headTime,
			WriteTimeout:      writeTime + waitTime + writeTime,
			IdleTimeout:       idleTime,
			MaxHeaderBytes:    headBytes,
			ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelDebug),
		},
	}
}

// orderly keeps strangers from holding what others need. Whoever is known has places of his own from the start. What
// nobody knows takes one only when all of it is there, and until then its connection goes when others need it.
func (s *Server) orderly(knows func(*http.Request) bool, next http.Handler) http.Handler {
	places := max(s.settings.Connections/pageShare, 1)
	known, strangers := make(chan struct{}, places), make(chan struct{}, places)

	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if !knows(request) {
			if s.arrives(writer, request, strangerBytes) {
				placed(writer, request, strangers, next.ServeHTTP)
			}

			return
		}

		placed(writer, request, known, func(writer http.ResponseWriter, request *http.Request) {
			wire.Claim(request.Context())

			if s.arrives(writer, request, pageBytes) {
				next.ServeHTTP(writer, request)
			}
		})
	})
}

func placed(writer http.ResponseWriter, request *http.Request, places chan struct{}, next http.HandlerFunc) {
	select {
	case places <- struct{}{}:
	default:
		turnAway(writer, http.StatusServiceUnavailable, "too many visitors, try again later")

		return
	}

	defer func() { <-places }()

	next(writer, request)
}

// arrives reads the whole body, so that whoever looks at it later does not wait for anybody.
func (s *Server) arrives(writer http.ResponseWriter, request *http.Request, limit int64) bool {
	body, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, limit))
	if err == nil {
		// Without all of the body the limit in time has to stay, because the HTTP server reads what is left.
		err = http.NewResponseController(writer).SetReadDeadline(time.Time{})
	}

	if err != nil {
		s.turnAwayFor(writer, err)

		return false
	}

	if len(body) > 0 {
		request.Body = io.NopCloser(bytes.NewReader(body))
	}

	return true
}

func (*Server) turnAwayFor(writer http.ResponseWriter, err error) {
	if _, large := errors.AsType[*http.MaxBytesError](err); large {
		turnAway(writer, http.StatusRequestEntityTooLarge, "too large")

		return
	}

	turnAway(writer, http.StatusRequestTimeout, "the request did not arrive in time")
}

// programs answers a request with an unknown token at once, without a place and without reading what follows the head.
func (s *Server) programs() http.Handler {
	arriving := s.orderly(func(*http.Request) bool { return true }, s.hub)

	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if !s.hub.Knows(request) {
			hurry(writer)
			s.hub.ServeHTTP(writer, request)

			return
		}

		arriving.ServeHTTP(writer, request)
	})
}

// hurry leaves little time for a body that nobody wants. The HTTP server reads it after the answer.
func hurry(writer http.ResponseWriter) {
	if err := http.NewResponseController(writer).SetReadDeadline(time.Now().Add(restTime)); err != nil {
		writer.Header().Set("Connection", "close")
	}
}

func turnAway(writer http.ResponseWriter, status int, text string) {
	hurry(writer)
	writer.Header().Set("Connection", "close")
	writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
	writer.Header().Set("Retry-After", "10")
	writer.WriteHeader(status)
	say(writer, text+"\n")
}

// prompt gives every request a time to arrive, also the rest of a body that nobody wants to read.
// The intake allows more once it knows the address.
func (s *Server) prompt(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if err := http.NewResponseController(writer).SetReadDeadline(time.Now().Add(pageTime)); err != nil {
			s.log.Error("a request has no limit in time", "error", err)
			turnAway(writer, http.StatusServiceUnavailable, "try again later")

			return
		}

		next.ServeHTTP(writer, request)
	})
}

// route takes webhooks out before anything looks at the path, because a router would clean it up or redirect.
func (s *Server) route(others http.Handler) http.Handler {
	programs := s.programs()

	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch {
		case strings.HasPrefix(request.URL.Path, intake.Prefix):
			s.intake.ServeHTTP(writer, request)
		case strings.HasPrefix(request.URL.Path, link.Prefix):
			programs.ServeHTTP(writer, request)
		default:
			others.ServeHTTP(writer, request)
		}
	})
}

func (s *Server) health(next http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(writer http.ResponseWriter, _ *http.Request) {
		hurry(writer)
		say(writer, "ok\n")
	})
	mux.HandleFunc("GET /readyz", s.ready)
	mux.Handle("/", next)

	return mux
}

func (s *Server) ready(writer http.ResponseWriter, request *http.Request) {
	hurry(writer)

	ctx, cancel := context.WithTimeout(context.WithoutCancel(request.Context()), readyTime)
	defer cancel()

	fail := func(text string) {
		writer.WriteHeader(http.StatusServiceUnavailable)

		say(writer, text+"\n")
	}

	select {
	case <-s.draining:
		fail("stopping")

		return
	default:
	}

	if err := s.store.Ready(ctx); err != nil {
		s.log.Error("not ready", "error", err)
		fail("the database does not answer")

		return
	}

	usage, err := s.store.Usage(ctx)

	switch {
	case err != nil:
		s.log.Error("not ready", "error", err)
		fail("the size of the storage is not known")
	case usage.Full:
		fail("the storage is full")
	default:
		say(writer, "ok\n")
	}
}

func (s *Server) serve(ctx context.Context, servers []listening) error {
	background, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()

	var (
		work   sync.WaitGroup
		accept sync.WaitGroup
	)

	forwarding, stopForwarding := context.WithCancel(background)
	defer stopForwarding()

	work.Go(func() { s.intake.Run(background) })
	work.Go(func() { forward.New(s.store, s.log, s.now).Run(forwarding) })
	work.Go(func() { s.hub.Run(background) })
	work.Go(func() { s.clean(background) })

	failed := make(chan error, len(servers))

	for _, one := range servers {
		accept.Go(func() {
			if err := one.server.Serve(one.listener); !errors.Is(err, http.ErrServerClosed) {
				failed <- fmt.Errorf("serve: %w", err)
			}
		})
	}

	var problem error

	select {
	case <-ctx.Done():
	case problem = <-failed:
	}

	close(s.draining)
	stopForwarding()
	s.web.Stop()
	s.hub.Stop()

	ending, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopTime)
	defer cancel()

	for _, one := range servers {
		if err := one.server.Shutdown(ending); err != nil {
			s.log.Warn("some connections were cut", "error", err)

			problem = errors.Join(problem, one.server.Close())
		}
	}

	accept.Wait()
	stop()
	work.Wait()

	return problem
}

// clean keeps the time and removes what is too old, in small steps, so that webhooks never wait long for the disk.
func (s *Server) clean(ctx context.Context) {
	ticker := time.NewTicker(s.settings.CleanEvery)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}

		drift, err := s.store.KeepTime(ctx)
		if err != nil && ctx.Err() == nil {
			s.log.Error("the time is not written down", "error", err)
		}

		if drift != 0 {
			s.log.Warn("the clock of the machine was set", "by", drift.String())
		}

		s.cleanAll(ctx)
	}
}

func (s *Server) cleanAll(ctx context.Context) {
	var undelivered int64

	for more := true; more && ctx.Err() == nil; {
		cleaned, err := s.store.Clean(ctx, s.settings.Keep)
		if err != nil && ctx.Err() == nil {
			s.log.Error("old webhooks are not deleted", "error", err)
		}

		undelivered += cleaned.Undelivered
		more = cleaned.More
	}

	if undelivered > 0 {
		s.log.Warn("webhooks were deleted by age before they reached their target", "count", undelivered)
	}
}

// setupCode returns a code that proves that somebody who reads the output of the server chooses the first password.
func (s *Server) setupCode(ctx context.Context) (string, error) {
	password, err := s.store.Password(ctx)
	if err != nil {
		return "", fmt.Errorf("password: %w", err)
	}

	if password != "" {
		return "", nil
	}

	return rand.Text()[:codeLength], nil
}

func (s *Server) greet(code string, listeners []net.Listener) {
	for _, one := range listeners {
		s.log.Info("listening", "address", one.Addr().String(), "data", s.settings.Data, "version", s.version)
	}

	if code == "" {
		return
	}

	say(s.notes, fmt.Sprintf("\nChoose a password at %s/setup\nSetup code: %s\n\n", s.settings.Admin, code))
}

func say(writer io.Writer, text string) {
	if _, err := io.WriteString(writer, text); err != nil {
		// Whoever asked is gone, and there is nobody else to tell.
		return
	}
}
