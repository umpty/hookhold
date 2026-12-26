package web

import (
	"fmt"
	"net/http"
	"time"

	"github.com/umpty/hookhold/internal/store"
)

const settingsPage = "settings"

type settingsContent struct {
	Usage   store.Usage
	Keep    string
	Version string
	Field   string
	Error   string
}

func (w *Web) settings(request *http.Request) (settingsContent, error) {
	usage, err := w.store.Usage(request.Context())

	return settingsContent{Usage: usage, Keep: days(w.options.Keep), Version: w.options.Version}, err //nolint:wrapcheck // the storage says what it was doing
}

func days(duration time.Duration) string {
	const day = 24 * time.Hour

	if duration%day != 0 {
		return duration.String()
	}

	if duration == day {
		return "1 day"
	}

	return fmt.Sprintf("%d days", duration/day)
}

func (w *Web) showSettings(writer http.ResponseWriter, request *http.Request) error {
	content, err := w.settings(request)
	if err != nil {
		return err
	}

	return w.show(writer, settingsPage, page{Title: "Settings", Section: settingsPage, Data: content})
}

func (w *Web) changePassword(writer http.ResponseWriter, request *http.Request) error {
	content, err := w.settings(request)
	if err != nil {
		return err
	}

	again := func(status int, field, problem string) error {
		content.Field, content.Error = field, problem

		return w.showStatus(writer, status, settingsPage, page{Title: "Settings", Section: settingsPage, Data: content})
	}

	if !w.mayTry(w.secret(request)) {
		return again(http.StatusTooManyRequests, "old", messageWait)
	}

	valid, err := w.signIn(request.Context(), &w.changing, request.PostFormValue("old"))
	if err != nil {
		return err
	}

	if !valid {
		return again(http.StatusUnprocessableEntity, "old", "Wrong password")
	}

	chosen := request.PostFormValue("password")
	if err := CheckPassword(chosen); err != nil {
		return again(http.StatusUnprocessableEntity, "password", sentence(err))
	}

	if err := w.store.SetPassword(request.Context(), HashPassword(chosen)); err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	return w.enter(writer, request, settingsPath)
}
