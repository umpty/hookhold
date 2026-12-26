package web

import (
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/umpty/hookhold/internal/guard"
	"github.com/umpty/hookhold/internal/store"
)

const (
	maxURL = 2000
	// unchanged stands for the password in an address that is not shown.
	unchanged = "********"
)

var (
	errTarget   = errors.New("needs an address such as https://app.example.com/webhooks")
	errInternal = errors.New("this address is in an internal network")
	errNever    = errors.New("this address is never allowed")
	errPassword = errors.New("the password has to be typed again for another address")
)

type targetForm struct {
	Target store.Target
	State  store.TargetState
	Inbox  store.Inbox
	Field  string
	Error  string
	Saved  bool
	// Token is only known right after it was made.
	Token string
}

func targetPath(id int64) string { return "/targets/" + strconv.FormatInt(id, 10) }

func (w *Web) showTargetForm(writer http.ResponseWriter, request *http.Request, status int, form *targetForm) error {
	inbox, err := w.store.Inbox(request.Context(), form.Target.InboxID)
	if err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	form.Inbox = inbox
	form.Target.URL = withoutPassword(form.Target.URL)

	title := "New target"
	if form.Target.ID != 0 {
		title = form.State.Name
	}

	return w.showStatus(writer, status, "target", page{Title: title, Section: inboxesPage, Data: form})
}

func (w *Web) showNewTarget(writer http.ResponseWriter, request *http.Request) error {
	return w.showTargetForm(writer, request, http.StatusOK, &targetForm{Target: store.Target{InboxID: number(request)}})
}

func (w *Web) createTarget(writer http.ResponseWriter, request *http.Request) error {
	form := &targetForm{Target: store.Target{InboxID: number(request), Kind: store.Address}}
	if request.PostFormValue("kind") == string(store.Connection) {
		form.Target.Kind = store.Connection
	}

	if err := readTarget(request, form); err != nil {
		return w.showTargetForm(writer, request, http.StatusUnprocessableEntity, form)
	}

	created, err := w.store.CreateTarget(request.Context(), &form.Target)
	if err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	if created.Kind == store.Connection {
		return redirect(writer, request, targetPath(created.ID))
	}

	return redirect(writer, request, inboxPath(form.Target.InboxID)+"#targets")
}

func readTarget(request *http.Request, form *targetForm) error {
	fail := func(field string, err error) error {
		form.Field, form.Error = field, sentence(err)

		return err
	}

	ticked := func(name string) bool { return request.PostFormValue(name) != "" }

	form.Target.Name = onOneLine(request.PostFormValue("name"))
	form.Target.KeepOrder = ticked("order")
	form.Target.SkipRepeats = ticked("repeats")

	if err := checkName(form.Target.Name); err != nil {
		return fail("name", err)
	}

	if form.Target.Kind == store.Connection {
		return nil
	}

	form.Target.URL = withPassword(strings.TrimSpace(request.PostFormValue("url")), form.Target.URL)
	form.Target.Internal = ticked("internal")
	form.Target.PassPath = ticked("path")

	if err := checkTarget(&form.Target); err != nil {
		return fail("url", err)
	}

	return nil
}

// checkTarget finds what can be known without looking up the name. Every call checks the address again.
func checkTarget(target *store.Target) error {
	address, err := url.Parse(target.URL)
	if err != nil || !isTarget(address) || len(target.URL) > maxURL {
		return errTarget
	}

	if password, _ := address.User.Password(); password == unchanged {
		return errPassword
	}

	reach := guard.Public
	if target.Internal {
		reach = guard.Internal
	}

	host := address.Hostname()
	if strings.EqualFold(host, "localhost") {
		host = "127.0.0.1"
	}

	literal, err := netip.ParseAddr(host)
	if err != nil {
		return nil //nolint:nilerr // it is a name
	}

	err = guard.Check(literal, reach)
	if errors.Is(err, guard.ErrNever) {
		return errNever
	}

	if err != nil {
		return errInternal
	}

	return nil
}

func isTarget(address *url.URL) bool {
	return (address.Scheme == "http" || address.Scheme == https) && address.Hostname() != "" && address.Fragment == ""
}

func (w *Web) targetState(request *http.Request) (*store.TargetState, error) {
	target, err := w.store.Target(request.Context(), number(request))
	if err != nil {
		return nil, err //nolint:wrapcheck // the storage says what it was doing
	}

	targets, err := w.store.Targets(request.Context(), target.InboxID)
	if err != nil {
		return nil, err //nolint:wrapcheck // the storage says what it was doing
	}

	for index := range targets {
		if targets[index].ID == target.ID {
			return &targets[index], nil
		}
	}

	return nil, store.ErrNotFound
}

func (w *Web) showTarget(writer http.ResponseWriter, request *http.Request) error {
	state, err := w.targetState(request)
	if err != nil {
		return err
	}

	return w.showTargetForm(writer, request, http.StatusOK, &targetForm{
		Target: state.Target, State: *state, Saved: request.URL.Query().Has("saved"),
	})
}

func (w *Web) updateTarget(writer http.ResponseWriter, request *http.Request) error {
	state, err := w.targetState(request)
	if err != nil {
		return err
	}

	form := &targetForm{Target: state.Target, State: *state}

	if err := readTarget(request, form); err != nil {
		return w.showTargetForm(writer, request, http.StatusUnprocessableEntity, form)
	}

	if err := w.store.UpdateTarget(request.Context(), &form.Target); err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	return redirect(writer, request, targetPath(state.ID)+"?saved")
}

func (w *Web) pauseTarget(writer http.ResponseWriter, request *http.Request) error {
	state, err := w.targetState(request)
	if err != nil {
		return err
	}

	state.Paused = request.PostFormValue("paused") != ""

	if err := w.store.UpdateTarget(request.Context(), &state.Target); err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	return redirect(writer, request, targetPath(state.ID))
}

// newToken shows a new token once. The one before it stops working.
func (w *Web) newToken(writer http.ResponseWriter, request *http.Request) error {
	state, err := w.targetState(request)
	if err != nil {
		return err
	}

	token, err := w.store.NewToken(request.Context(), state.ID)
	if err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	return w.showTargetForm(writer, request, http.StatusOK, &targetForm{Target: state.Target, State: *state, Token: token})
}

func (w *Web) retryTarget(writer http.ResponseWriter, request *http.Request) error {
	if err := w.store.RetryNow(request.Context(), number(request)); err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	return redirect(writer, request, targetPath(number(request)))
}

func (w *Web) confirmTarget(writer http.ResponseWriter, request *http.Request, do, text string) error {
	state, err := w.targetState(request)
	if err != nil {
		return err
	}

	return w.show(writer, "confirm", page{Title: do + " " + state.Name, Section: inboxesPage, Data: confirmation{
		Text: counted(int(state.Waiting), "waiting request is not sent", "waiting requests are not sent") + text,
		Do:   do, Path: request.URL.Path, Back: targetPath(state.ID),
	}})
}

func (w *Web) showSkipTarget(writer http.ResponseWriter, request *http.Request) error {
	return w.confirmTarget(writer, request, "Skip waiting", ". They can be replayed.")
}

func (w *Web) skipTarget(writer http.ResponseWriter, request *http.Request) error {
	if err := w.store.SkipWaiting(request.Context(), number(request)); err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	return redirect(writer, request, targetPath(number(request)))
}

func (w *Web) showDeleteTarget(writer http.ResponseWriter, request *http.Request) error {
	return w.confirmTarget(writer, request, "Delete", ". What was sent stays visible.")
}

func (w *Web) deleteTarget(writer http.ResponseWriter, request *http.Request) error {
	state, err := w.targetState(request)
	if err != nil {
		return err
	}

	if err := w.store.DeleteTarget(request.Context(), state.ID); err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	return redirect(writer, request, inboxPath(state.InboxID)+"#targets")
}

func withoutPassword(address string) string {
	parsed, err := url.Parse(address)
	if err != nil || parsed.User == nil {
		return address
	}

	if _, found := parsed.User.Password(); !found {
		return address
	}

	parsed.User = url.UserPassword(parsed.User.Username(), unchanged)

	return parsed.String()
}

// withPassword puts the stored password back when the owner left it alone. For another host it has to be typed again,
// because the stored one would go there.
func withPassword(address, stored string) string {
	parsed, err := url.Parse(address)
	if err != nil || parsed.User == nil {
		return address
	}

	known, err := url.Parse(stored)
	if password, found := parsed.User.Password(); err != nil || !found || password != unchanged || known.User == nil {
		return address
	}

	password, found := known.User.Password()
	if !found || parsed.Scheme != known.Scheme || parsed.Host != known.Host || parsed.User.Username() != known.User.Username() {
		return address
	}

	parsed.User = url.UserPassword(known.User.Username(), password)

	return parsed.String()
}

// hostOf shows where a target is without what may be secret in its address.
func hostOf(address string) string {
	parsed, err := url.Parse(address)
	if err != nil {
		return ""
	}

	return parsed.Scheme + "://" + parsed.Host
}
