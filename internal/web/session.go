package web

import (
	"crypto/subtle"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"golang.org/x/time/rate"
)

const (
	cookieLife  = 30 * 24 * time.Hour
	secureName  = "__Host-hookhold"
	plainName   = "hookhold"
	messageWait = "Too many attempts, wait a minute"
	signInTitle = "Sign in"
	setupTitle  = "Choose a password"
	loginPage   = "login"
	setupPage   = "setup"
	redirectKey = "to"
	networkBits = 64
)

type signInForm struct {
	To    string
	Error string
	Field string
}

func (w *Web) cookie(secret string, life time.Duration) *http.Cookie {
	secure := w.options.URL.Scheme == https

	name := plainName
	if secure {
		name = secureName
	}

	return &http.Cookie{ //nolint:gosec // it is secure wherever the address is https, and plain only on this machine or when the owner says so
		Name: name, Value: secret, Path: "/", MaxAge: int(life.Seconds()),
		Secure: secure, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	}
}

func (w *Web) secret(request *http.Request) string {
	found, err := request.Cookie(w.cookie("", 0).Name)
	if err != nil {
		return ""
	}

	return found.Value
}

func (w *Web) signedIn(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		w.handle(func(writer http.ResponseWriter, request *http.Request) error {
			valid, err := w.store.UseSession(request.Context(), w.secret(request))
			if err != nil {
				return err //nolint:wrapcheck // the storage says what it was doing
			}

			if !valid {
				return w.askToSignIn(writer, request)
			}

			next.ServeHTTP(writer, request)

			return nil
		})(writer, request)
	})
}

func (w *Web) askToSignIn(writer http.ResponseWriter, request *http.Request) error {
	password, err := w.store.Password(request.Context())
	if err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	if password == "" {
		return redirect(writer, request, setupPath)
	}

	if request.Method != http.MethodGet || request.URL.Path == "/live" {
		return w.showStatus(writer, http.StatusUnauthorized, loginPage, page{Title: signInTitle, Data: signInForm{Error: "Sign in again"}})
	}

	if request.URL.RequestURI() == "/" {
		return redirect(writer, request, loginPath)
	}

	return redirect(writer, request, loginPath+"?"+redirectKey+"="+queryEscape(request.URL.RequestURI()))
}

func (w *Web) showSetup(writer http.ResponseWriter, request *http.Request) error {
	password, err := w.store.Password(request.Context())
	if err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	if password != "" {
		return redirect(writer, request, loginPath)
	}

	return w.show(writer, setupPage, page{Title: setupTitle, Data: signInForm{}})
}

func (w *Web) setup(writer http.ResponseWriter, request *http.Request) error {
	password, err := w.store.Password(request.Context())
	if err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	if password != "" {
		return redirect(writer, request, loginPath)
	}

	again := func(status int, field, problem string) error {
		return w.showStatus(writer, status, setupPage, page{Title: setupTitle, Data: signInForm{Field: field, Error: problem}})
	}

	if !w.mayTry(visitor(request)) {
		return again(http.StatusTooManyRequests, "code", messageWait)
	}

	code := strings.ToUpper(strings.Join(strings.Fields(request.PostFormValue("code")), ""))
	if w.options.SetupCode == "" || subtle.ConstantTimeCompare([]byte(code), []byte(w.options.SetupCode)) != 1 {
		return again(http.StatusUnprocessableEntity, "code", "Not the code that hookhold printed at its last start")
	}

	chosen := request.PostFormValue("password")
	if err := CheckPassword(chosen); err != nil {
		return again(http.StatusUnprocessableEntity, "password", sentence(err))
	}

	if err := w.store.SetPassword(request.Context(), HashPassword(chosen)); err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	return w.enter(writer, request, "/inboxes/new")
}

func (w *Web) showLogin(writer http.ResponseWriter, request *http.Request) error {
	valid, err := w.store.UseSession(request.Context(), w.secret(request))
	if err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	to := request.URL.Query().Get(redirectKey)
	if valid {
		return redirect(writer, request, localPath(to))
	}

	password, err := w.store.Password(request.Context())
	if err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	if password == "" {
		return redirect(writer, request, setupPath)
	}

	return w.show(writer, loginPage, page{Title: signInTitle, Data: signInForm{To: to}})
}

func (w *Web) login(writer http.ResponseWriter, request *http.Request) error {
	to := request.PostFormValue(redirectKey)
	again := func(status int, problem string) error {
		return w.showStatus(writer, status, loginPage, page{Title: signInTitle, Data: signInForm{To: to, Error: problem}})
	}

	if !w.mayTry(visitor(request)) {
		return again(http.StatusTooManyRequests, messageWait)
	}

	valid, err := w.signIn(request.Context(), &w.guessing, request.PostFormValue("password"))
	if err != nil {
		return err
	}

	if !valid {
		return again(http.StatusUnprocessableEntity, "Wrong password")
	}

	return w.enter(writer, request, localPath(to))
}

func (w *Web) enter(writer http.ResponseWriter, request *http.Request, to string) error {
	secret, err := w.store.NewSession(request.Context())
	if err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	http.SetCookie(writer, w.cookie(secret, cookieLife))

	return redirect(writer, request, to)
}

func (w *Web) logout(writer http.ResponseWriter, request *http.Request) error {
	if err := w.store.EndSession(request.Context(), w.secret(request)); err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	http.SetCookie(writer, w.cookie("", -time.Second))

	return redirect(writer, request, loginPath)
}

// Knows tells whether a request comes from somebody who is signed in. It looks at nothing but the head.
func (w *Web) Knows(request *http.Request) bool {
	secret := w.secret(request)
	if secret == "" {
		return false
	}

	valid, err := w.store.UseSession(request.Context(), secret)
	if err != nil && request.Context().Err() == nil {
		w.options.Log.Error("a session is not looked up", "error", err)
	}

	return valid
}

// mayTry limits how often one visitor or one session may guess a password or a code.
func (w *Web) mayTry(who string) bool {
	w.mutex.Lock()
	defer w.mutex.Unlock()

	if len(w.senders) >= knownSenders {
		clear(w.senders)
	}

	limiter, found := w.senders[who]
	if !found {
		limiter = rate.NewLimiter(rate.Every(triesPerTime), tries)
		w.senders[who] = limiter
	}

	return limiter.AllowN(w.options.Now(), 1)
}

// visitor tells who asks. Behind a proxy that is the last address the proxy wrote down, because otherwise
// one stranger who guesses would lock everybody out. Whoever is on this side of the proxy may lie about it.
// With IPv6 one visitor has a whole network of addresses.
func visitor(request *http.Request) string {
	address := remote(request)

	parsed, err := netip.ParseAddr(address)
	if err != nil || parsed.Unmap().Is4() {
		return address
	}

	network, err := parsed.WithZone("").Prefix(networkBits)
	if err != nil {
		return address
	}

	return network.String()
}

func remote(request *http.Request) string {
	host, _, err := net.SplitHostPort(request.RemoteAddr)
	if err != nil {
		return request.RemoteAddr
	}

	peer := net.ParseIP(host)
	came := request.Header.Values("X-Forwarded-For")

	if peer == nil || !peer.IsLoopback() && !peer.IsPrivate() || len(came) == 0 {
		return host
	}

	last := came[len(came)-1]

	return strings.TrimSpace(last[strings.LastIndex(last, ",")+1:])
}

// localPath only lets a path of this site through.
func localPath(path string) string {
	if len(path) < 2 || path[0] != '/' || path[1] == '/' || path[1] == '\\' || strings.ContainsAny(path, "\\\r\n\t") {
		return "/"
	}

	return path
}

// sentence turns the error of a field into text for the page.
func sentence(err error) string {
	for inner := errors.Unwrap(err); inner != nil; inner = errors.Unwrap(err) {
		err = inner
	}

	text := err.Error()

	return strings.ToUpper(text[:1]) + text[1:]
}
