package web

import (
	"net/http"
	"net/url"
	"strconv"

	"github.com/umpty/hookhold/internal/store"
)

// showReplay asks before everything that a filter finds is sent again.
// The newest request is fixed here, so that exactly what was counted is sent.
func (w *Web) showReplay(writer http.ResponseWriter, request *http.Request) error {
	ctx := request.Context()
	query := request.URL.Query()

	target, err := w.store.Target(ctx, parseID(query.Get("target")))
	if err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	filter := filterOf(query)
	filter.InboxID = target.InboxID

	newest, err := w.store.Newest(ctx)
	if err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	count, err := w.store.Count(ctx, filter, newest)
	if err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	return w.show(writer, "confirm", page{Title: "Replay to " + target.Name, Section: requestsPage, Data: confirmation{
		Text: counted(count, "request is sent again.", "requests are sent again, in the order of arrival."),
		Do:   "Replay", Path: "/replay", Back: "/?" + queryOf(filter).Encode(),
		Fields: []field{
			{"target", strconv.FormatInt(target.ID, 10)},
			{"newest", strconv.FormatInt(newest, 10)},
			{"show", string(filter.Show)},
			{"q", filter.Text},
		},
	}})
}

// replay sends chosen requests again, or everything a filter finds up to the newest one that was counted.
func (w *Web) replay(writer http.ResponseWriter, request *http.Request) error {
	ctx := request.Context()

	target, err := w.store.Target(ctx, parseID(request.PostFormValue("target")))
	if err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	uids := request.PostForm["uid"]

	if request.PostFormValue("all") != "" {
		query := url.Values{"target": {request.PostFormValue("target")}, "show": {request.PostFormValue("show")}, "q": {request.PostFormValue("q")}}

		return redirect(writer, request, "/replay?"+query.Encode())
	}

	if newest := parseID(request.PostFormValue("newest")); newest > 0 {
		filter := filterOf(request.PostForm)
		_, err = w.store.ReplayAll(ctx, filter, newest, target.ID)
	} else {
		_, err = w.store.Replay(ctx, uids, target.ID)
	}

	if err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	if len(uids) == 1 && request.PostFormValue("from") == "request" {
		return redirect(writer, request, "/requests/"+url.PathEscape(uids[0])+"#deliveries")
	}

	return redirect(writer, request, "/?"+queryOf(store.Filter{InboxID: target.InboxID}).Encode())
}
