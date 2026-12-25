package web

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/umpty/hookhold/internal/signature"
	"github.com/umpty/hookhold/internal/store"
)

const (
	maxName    = 80
	maxSecrets = 5
	maxSecret  = 500

	inboxesPage = "inboxes"
)

var (
	errName    = errors.New("a name is needed")
	errLong    = errors.New("at most 80 characters")
	errSecrets = errors.New("at most 5 secrets of 500 characters")
)

type inboxForm struct {
	Inbox     store.Inbox
	State     store.InboxState
	Providers []choice
	// Known is how many secrets are stored. The secrets are never shown.
	Known int
	// Field has the problem that Error names.
	Field string
	Error string
	Saved bool
	Count int
}

func providers() []choice {
	return []choice{
		{string(signature.None), "Not checked"},
		{string(signature.Stripe), "Stripe"},
		{string(signature.GitHub), "GitHub"},
		{string(signature.Shopify), "Shopify"},
		{string(signature.Slack), "Slack"},
		{string(signature.Standard), "Standard Webhooks"},
	}
}

func (w *Web) showInboxes(writer http.ResponseWriter, request *http.Request) error {
	inboxes, err := w.store.Inboxes(request.Context())
	if err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	return w.show(writer, inboxesPage, page{Title: "Inboxes", Section: inboxesPage, Data: inboxes})
}

func (w *Web) showNewInbox(writer http.ResponseWriter, _ *http.Request) error {
	return w.showInboxForm(writer, http.StatusOK, &inboxForm{})
}

func (w *Web) showInboxForm(writer http.ResponseWriter, status int, form *inboxForm) error {
	form.Providers = providers()

	title := "New inbox"
	if form.Inbox.ID != 0 {
		title = form.State.Name
	}

	return w.showStatus(writer, status, "inbox", page{Title: title, Section: inboxesPage, Data: form})
}

func (w *Web) createInbox(writer http.ResponseWriter, request *http.Request) error {
	form := &inboxForm{}

	if err := readInbox(request, form); err != nil {
		return w.showInboxForm(writer, http.StatusUnprocessableEntity, form)
	}

	inbox, err := w.store.CreateInbox(request.Context(), form.Inbox.Name, form.Inbox.Scheme)
	if err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	return redirect(writer, request, inboxesPath+"/"+strconv.FormatInt(inbox.ID, 10))
}

// readInbox takes the fields of the form into the inbox. A problem is also noted in the form.
func readInbox(request *http.Request, form *inboxForm) error {
	fail := func(field string, err error) error {
		form.Field, form.Error = field, sentence(err)

		return err
	}

	known := form.Inbox.Scheme

	form.Inbox.Name = onOneLine(request.PostFormValue("name"))
	form.Inbox.Scheme = signature.Scheme{
		Provider: signature.Provider(request.PostFormValue("provider")),
		Endpoint: strings.TrimSpace(request.PostFormValue("endpoint")),
	}

	if err := checkName(form.Inbox.Name); err != nil {
		return fail("name", err)
	}

	secrets, err := readSecrets(request.PostFormValue("secrets"))
	if err != nil {
		return fail("secrets", err)
	}

	form.Inbox.Scheme.Secrets = secrets

	if len(secrets) == 0 && known.Provider == form.Inbox.Scheme.Provider {
		form.Inbox.Scheme.Secrets = known.Secrets
	}

	if form.Inbox.Scheme.Provider == signature.None {
		form.Inbox.Scheme = signature.Scheme{}
	}

	if form.Inbox.Scheme.Provider != signature.Standard {
		form.Inbox.Scheme.Endpoint = ""
	}

	if err := form.Inbox.Scheme.Validate(); err != nil {
		return fail("secrets", err)
	}

	return nil
}

func readSecrets(text string) ([]string, error) {
	var secrets []string

	for line := range strings.Lines(text) {
		if secret := strings.TrimSpace(line); secret != "" {
			secrets = append(secrets, secret)
		}
	}

	if len(secrets) > maxSecrets || slices.ContainsFunc(secrets, func(secret string) bool { return len(secret) > maxSecret }) {
		return nil, errSecrets
	}

	return secrets, nil
}

func checkName(name string) error {
	switch {
	case name == "":
		return errName
	case len([]rune(name)) > maxName:
		return errLong
	default:
		return nil
	}
}

func (w *Web) inboxState(request *http.Request) (store.InboxState, error) {
	inboxes, err := w.store.Inboxes(request.Context())
	if err != nil {
		return store.InboxState{}, err //nolint:wrapcheck // the storage says what it was doing
	}

	id := number(request)

	for index := range inboxes {
		if inboxes[index].ID == id {
			return inboxes[index], nil
		}
	}

	return store.InboxState{}, store.ErrNotFound
}

func (w *Web) showInbox(writer http.ResponseWriter, request *http.Request) error {
	state, err := w.inboxState(request)
	if err != nil {
		return err
	}

	return w.showInboxForm(writer, http.StatusOK, &inboxForm{
		Inbox: state.Inbox, State: state, Known: len(state.Scheme.Secrets), Saved: request.URL.Query().Has("saved"),
	})
}

func (w *Web) updateInbox(writer http.ResponseWriter, request *http.Request) error {
	state, err := w.inboxState(request)
	if err != nil {
		return err
	}

	form := &inboxForm{Inbox: state.Inbox, State: state, Known: len(state.Scheme.Secrets)}

	if err := readInbox(request, form); err != nil {
		return w.showInboxForm(writer, http.StatusUnprocessableEntity, form)
	}

	if err := w.store.UpdateInbox(request.Context(), &form.Inbox); err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	return redirect(writer, request, inboxesPath+"/"+strconv.FormatInt(state.ID, 10)+"?saved")
}

func (w *Web) showDeleteInbox(writer http.ResponseWriter, request *http.Request) error {
	state, err := w.inboxState(request)
	if err != nil {
		return err
	}

	newest, err := w.store.Newest(request.Context())
	if err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	count, err := w.store.Count(request.Context(), store.Filter{InboxID: state.ID}, newest)
	if err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	return w.show(writer, "delete", page{Title: "Delete " + state.Name, Section: inboxesPage, Data: inboxForm{State: state, Count: count}})
}

func (w *Web) deleteInbox(writer http.ResponseWriter, request *http.Request) error {
	state, err := w.inboxState(request)
	if err != nil {
		return err
	}

	if err := w.store.DeleteInbox(request.Context(), state.ID); err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	return redirect(writer, request, inboxesPath)
}

func (w *Web) forgetRefusals(writer http.ResponseWriter, request *http.Request) error {
	if err := w.store.ForgetRefusals(request.Context(), number(request)); err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	return redirect(writer, request, inboxesPath)
}
