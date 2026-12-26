// Package web is the side of the server that only the owner sees.
package web

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/umpty/hookhold/internal/store"
)

const (
	formBytes    = 64 << 10
	tries        = 10
	triesPerTime = 6 * time.Second
	knownSenders = 10000
	versionBytes = 6
	https        = "https"
	loginPath    = "/login"
	setupPath    = "/setup"
	inboxesPath  = "/inboxes"
	settingsPath = "/settings"
)

//go:embed pages/*.html
var pages embed.FS

//go:embed static/*
var static embed.FS

// Options are what the pages need to know about the installation.
type Options struct {
	// URL is the address of the pages.
	URL *url.URL
	// Public is the address that senders use.
	Public *url.URL
	// Keep is how long a webhook stays.
	Keep time.Duration
	// Version is shown in the settings.
	Version string
	// SetupCode has to be entered to choose the first password.
	SetupCode string
	Log       *slog.Logger
	Now       func() time.Time
	// Connected tells whether the program of a target is connected right now.
	Connected func(target int64) bool
}

// Web serves the pages.
type Web struct {
	store   *store.Store
	options *Options
	pages   map[string]*template.Template
	assets  map[string]asset
	handler http.Handler
	stop    chan struct{}

	// Strangers who guess wait for each other, and somebody who is signed in does not wait for them.
	guessing sync.Mutex
	changing sync.Mutex

	mutex   sync.Mutex
	senders map[string]*rate.Limiter
}

type asset struct {
	content []byte
	kind    string
	name    string
}

// New prepares the pages.
func New(storage *store.Store, options *Options) (*Web, error) {
	web := &Web{
		store: storage, options: options,
		pages: map[string]*template.Template{}, assets: map[string]asset{},
		stop: make(chan struct{}), senders: map[string]*rate.Limiter{},
	}

	if err := web.loadAssets(); err != nil {
		return nil, err
	}

	if err := web.loadPages(); err != nil {
		return nil, err
	}

	web.handler = web.routes()

	return web, nil
}

// Stop ends the connections that would stay open for ever.
func (w *Web) Stop() { close(w.stop) }

func (w *Web) loadAssets() error {
	kinds := map[string]string{
		"css": "text/css; charset=utf-8", "js": "text/javascript; charset=utf-8", "svg": "image/svg+xml",
	}

	files, err := fs.ReadDir(static, "static")
	if err != nil {
		return fmt.Errorf("assets: %w", err)
	}

	for _, file := range files {
		content, err := static.ReadFile("static/" + file.Name())
		if err != nil {
			return fmt.Errorf("assets: %w", err)
		}

		sum := sha256.Sum256(content)
		base, extension, _ := strings.Cut(file.Name(), ".")
		name := "/static/" + base + "." + hex.EncodeToString(sum[:versionBytes]) + "." + extension
		w.assets[file.Name()] = asset{content: content, kind: kinds[extension], name: name}
	}

	return nil
}

func (w *Web) loadPages() error {
	functions := template.FuncMap{
		"asset":   func(name string) string { return w.assets[name].name },
		"size":    size,
		"clock":   clockTime,
		"machine": machineTime,
		"lasting": lasting,
		"plain":   plainText,
		"add":     func(sum int, count int64) int { return sum + int(count) },
		"host":    hostOf,
		"connected": func(target store.TargetState) bool {
			return target.Kind == store.Connection && w.options.Connected(target.ID)
		},
		"answer":  func(content []byte) []span { return visible(strings.ReplaceAll(string(content), "\r\n", "\n"), "\n\t") },
		"visible": func(text string) []span { return visible(text, "") },
		"path":    func(path string) []span { return visible(maskQuery(path, masked), "") },
	}

	files, err := fs.ReadDir(pages, "pages")
	if err != nil {
		return fmt.Errorf("pages: %w", err)
	}

	for _, file := range files {
		if file.Name() == "layout.html" {
			continue
		}

		page, err := template.New("layout.html").Funcs(functions).ParseFS(pages, "pages/layout.html", "pages/"+file.Name())
		if err != nil {
			return fmt.Errorf("pages: %w", err)
		}

		w.pages[strings.TrimSuffix(file.Name(), ".html")] = page
	}

	return nil
}

func (w *Web) routes() http.Handler {
	owner := http.NewServeMux()

	for pattern, handler := range map[string]func(http.ResponseWriter, *http.Request) error{
		"GET /{$}":                   w.showRequests,
		"GET /requests/{uid}":        w.showRequest,
		"GET /requests/{uid}/body":   w.sendBody,
		"GET /requests/{uid}/raw":    w.sendRaw,
		"GET /inboxes":               w.showInboxes,
		"GET /inboxes/new":           w.showNewInbox,
		"POST /inboxes":              w.createInbox,
		"GET /inboxes/{id}":          w.showInbox,
		"POST /inboxes/{id}":         w.updateInbox,
		"GET /inboxes/{id}/delete":   w.showDeleteInbox,
		"POST /inboxes/{id}/delete":  w.deleteInbox,
		"POST /inboxes/{id}/refused": w.forgetRefusals,
		"GET /inboxes/{id}/targets":  w.showNewTarget,
		"POST /inboxes/{id}/targets": w.createTarget,
		"GET /targets/{id}":          w.showTarget,
		"POST /targets/{id}":         w.updateTarget,
		"POST /targets/{id}/pause":   w.pauseTarget,
		"POST /targets/{id}/retry":   w.retryTarget,
		"POST /targets/{id}/token":   w.newToken,
		"GET /targets/{id}/skip":     w.showSkipTarget,
		"POST /targets/{id}/skip":    w.skipTarget,
		"GET /targets/{id}/delete":   w.showDeleteTarget,
		"POST /targets/{id}/delete":  w.deleteTarget,
		"GET /replay":                w.showReplay,
		"POST /replay":               w.replay,
		"GET /delete":                w.showDelete,
		"POST /delete":               w.deleteRequests,
		"GET /settings":              w.showSettings,
		"POST /settings/password":    w.changePassword,
		"POST /logout":               w.logout,
	} {
		owner.HandleFunc(pattern, w.handle(handler))
	}

	owner.HandleFunc("GET /live", w.live)
	owner.HandleFunc("/", w.handle(func(http.ResponseWriter, *http.Request) error { return store.ErrNotFound }))

	open := http.NewServeMux()
	open.HandleFunc("GET /setup", w.handle(w.showSetup))
	open.HandleFunc("POST /setup", w.handle(w.setup))
	open.HandleFunc("GET /login", w.handle(w.showLogin))
	open.HandleFunc("POST /login", w.handle(w.login))
	open.HandleFunc("GET /static/{name}", w.serveAsset)
	open.Handle("/", w.signedIn(owner))

	protection := http.NewCrossOriginProtection()
	protection.SetDenyHandler(w.handle(func(writer http.ResponseWriter, _ *http.Request) error {
		return w.problem(writer, http.StatusForbidden, "The form was sent from another site")
	}))

	return w.headers(w.onlyHere(protection.Handler(open)))
}

// ServeHTTP serves the pages.
func (w *Web) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	w.handler.ServeHTTP(writer, request)
}

func (w *Web) headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		header := writer.Header()
		header.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; "+
			"connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("Referrer-Policy", "no-referrer")
		header.Set("Cross-Origin-Opener-Policy", "same-origin")
		header.Set("Cross-Origin-Resource-Policy", "same-origin")
		header.Set("Permissions-Policy", "camera=(), geolocation=(), microphone=(), payment=(), usb=()")
		header.Set("Cache-Control", "no-store")

		if w.options.URL.Scheme == https {
			header.Set("Strict-Transport-Security", "max-age=63072000")
		}

		next.ServeHTTP(writer, request)
	})
}

// onlyHere refuses other host names. A foreign name that points to this address could otherwise read the pages
// in the browser of the owner.
func (w *Web) onlyHere(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if !sameHost(w.options.URL, request.Host) {
			writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
			writer.WriteHeader(http.StatusMisdirectedRequest)

			say(writer, "This host name is not the one in HOOKHOLD_URL.\n")

			return
		}

		next.ServeHTTP(writer, request)
	})
}

func sameHost(own *url.URL, host string) bool {
	if strings.EqualFold(own.Host, host) {
		return true
	}

	asked := url.URL{Scheme: own.Scheme, Host: host}

	return port(own) == port(&asked) && (strings.EqualFold(own.Hostname(), asked.Hostname()) || isLoopback(own.Hostname()) && isLoopback(asked.Hostname()))
}

func port(address *url.URL) string {
	switch {
	case address.Port() != "":
		return address.Port()
	case address.Scheme == https:
		return "443"
	default:
		return "80"
	}
}

func isLoopback(host string) bool {
	address := net.ParseIP(host)

	return strings.EqualFold(host, "localhost") || address != nil && address.IsLoopback()
}

func (w *Web) serveAsset(writer http.ResponseWriter, request *http.Request) {
	for _, one := range w.assets {
		if one.name == request.URL.Path {
			writer.Header().Set("Content-Type", one.kind)
			writer.Header().Set("Cache-Control", "public, max-age=31536000, immutable")

			say(writer, string(one.content))

			return
		}
	}

	http.NotFound(writer, request)
}

// handle turns errors into pages.
func (w *Web) handle(do func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		request.Body = http.MaxBytesReader(writer, request.Body, formBytes)

		err := do(writer, request)

		switch {
		case err == nil, errors.Is(err, context.Canceled):
		case errors.Is(err, store.ErrNotFound):
			err = w.problem(writer, http.StatusNotFound, "Not found")
		default:
			w.options.Log.Error("a page failed", "error", err)
			err = w.problem(writer, http.StatusInternalServerError, "That did not work")
		}

		if err != nil && !errors.Is(err, context.Canceled) {
			w.options.Log.Error("a page is not shown", "error", err)
		}
	}
}

func (w *Web) problem(writer http.ResponseWriter, status int, text string) error {
	return w.showStatus(writer, status, "problem", page{Title: text})
}

type page struct {
	Title string
	// Section marks the part of the navigation.
	Section string
	Public  string
	Data    any
}

func (w *Web) show(writer http.ResponseWriter, name string, content page) error {
	return w.showStatus(writer, http.StatusOK, name, content)
}

func (w *Web) showStatus(writer http.ResponseWriter, status int, name string, content page) error {
	content.Public = strings.TrimSuffix(w.options.Public.String(), "/")

	var buffer strings.Builder
	if err := w.pages[name].Execute(&buffer, content); err != nil {
		return fmt.Errorf("page %s: %w", name, err)
	}

	writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	writer.WriteHeader(status)

	say(writer, buffer.String())

	return nil
}

func say(writer io.Writer, text string) {
	if _, err := io.WriteString(writer, text); err != nil {
		// The browser is gone, and there is nobody else to tell.
		return
	}
}

func number(request *http.Request) int64 { return parseID(request.PathValue("id")) }

// parseID returns zero for everything that is no number, which nothing has.
func parseID(text string) int64 {
	id, err := strconv.ParseInt(text, 10, 64)
	if err != nil || id < 0 {
		return 0
	}

	return id
}

func redirect(writer http.ResponseWriter, request *http.Request, path string) error {
	http.Redirect(writer, request, path, http.StatusSeeOther) //nolint:gosec // localPath checks what comes from outside

	return nil
}
