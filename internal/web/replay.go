package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/umpty/hookhold/internal/signature"
	"github.com/umpty/hookhold/internal/store"
)

const (
	replayPath = "/replay"
	deletePath = "/delete"
)

// choiceOf reads which requests a form or an address means: the ticked ones, or all that the filter finds.
func choiceOf(values url.Values) store.Filter {
	filter := filterOf(values)
	if values.Get("all") == "" {
		filter.UIDs = append([]string{}, values["uid"]...)
	}

	return filter
}

func (w *Web) counts(ctx context.Context, newest int64, filters ...*store.Filter) ([]int, error) {
	found := make([]int, 0, len(filters))

	for _, filter := range filters {
		count, err := w.store.Count(ctx, filter, newest)
		if err != nil {
			return nil, err //nolint:wrapcheck // the storage says what it was doing
		}

		found = append(found, count)
	}

	return found, nil
}

// again is a replay that was counted.
type again struct {
	target store.Target
	filter store.Filter
	newest int64
	// sent is how many are sent, elsewhere how many of the chosen ones have another state at this target,
	// and unsigned how many have a bad signature.
	sent, elsewhere, unsigned int
}

// count finds out what a replay would do. The newest request is fixed, so that exactly what was counted is sent.
func (w *Web) count(ctx context.Context, values url.Values) (*again, error) {
	target, err := w.store.Target(ctx, parseID(values.Get("target")))
	if err != nil {
		return nil, err //nolint:wrapcheck // the storage says what it was doing
	}

	newest := parseID(values.Get("newest"))
	if newest == 0 {
		if newest, err = w.store.Newest(ctx); err != nil {
			return nil, err //nolint:wrapcheck // the storage says what it was doing
		}
	}

	chosen := choiceOf(values)
	chosen.InboxID = target.InboxID
	there, signed := chosen, chosen
	there.TargetID, signed.TargetID, signed.Signed = target.ID, target.ID, true

	if signed.Accepted, err = w.acceptedNow(ctx, target.InboxID, &there, newest); err != nil {
		return nil, err
	}

	found, err := w.counts(ctx, newest, &chosen, &there, &signed)
	if err != nil {
		return nil, err
	}

	if chosen.UIDs != nil && chosen.Show == store.ShowAll && found[0] < len(chosen.UIDs) {
		return nil, store.ErrNotFound
	}

	signed.Signed = values.Get("unsigned") == ""

	return &again{
		target: target, filter: signed, newest: newest, sent: found[2], elsewhere: found[0] - found[1], unsigned: found[1] - found[2],
	}, nil
}

// acceptedNow finds requests that came with a bad signature and are good by the present settings. That is what a wrong
// secret leaves behind once it is corrected, and it has to be told from what is forged.
func (w *Web) acceptedNow(ctx context.Context, inboxID int64, filter *store.Filter, newest int64) ([]int64, error) {
	inbox, err := w.store.Inbox(ctx, inboxID)
	if err != nil {
		return nil, err //nolint:wrapcheck // the storage says what it was doing
	}

	bad, err := w.store.Unsigned(ctx, filter, newest)
	if err != nil {
		return nil, err //nolint:wrapcheck // the storage says what it was doing
	}

	var accepted []int64

	for index := range bad {
		content, err := w.store.Content(ctx, bad[index].ID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}

		if err != nil {
			return nil, err //nolint:wrapcheck // the storage says what it was doing
		}

		if now := checkAgain(&inbox, &bad[index], &content); now == signature.Valid {
			accepted = append(accepted, bad[index].ID)
		}
	}

	return accepted, nil
}

// showReplay asks before requests are sent again.
func (w *Web) showReplay(writer http.ResponseWriter, request *http.Request) error {
	query := request.URL.Query()

	again, err := w.count(request.Context(), query)
	if err != nil {
		return err
	}

	shown := confirmation{
		Text: counted(again.sent, "request is sent again.", "requests are sent again, in the order of arrival."),
		Do:   "Replay", Path: replayPath, Back: back(query), Idle: again.sent+again.unsigned == 0, Fields: fieldsOf(query, again.newest),
	}

	if again.elsewhere > 0 {
		shown.Notes = append(shown.Notes, counted(again.elsewhere, "request has another state there and is left out.", "requests have another state there and are left out."))
	}

	if again.unsigned > 0 {
		shown.Tick = field{"unsigned", counted(again.unsigned, "request with a bad signature too", "requests with a bad signature too")}
	}

	return w.show(writer, "confirm", page{Title: "Replay to " + again.target.Name, Section: requestsPage, Data: shown})
}

// fieldsOf repeats a choice in a form that is sent when the owner agrees.
func fieldsOf(values url.Values, newest int64) []field {
	fields := []field{{"newest", strconv.FormatInt(newest, 10)}}

	for _, name := range []string{"target", "inbox", "show", "q", "all", "from", "uid"} {
		for _, value := range values[name] {
			fields = append(fields, field{name, value})
		}
	}

	return fields
}

// back leads to where the choice was made.
func back(values url.Values) string {
	if uids := values["uid"]; len(uids) == 1 && values.Get("from") == "request" {
		return "/requests/" + url.PathEscape(uids[0])
	}

	filter := filterOf(values)

	return "/?" + queryOf(&filter).Encode()
}

// replay sends requests again. It asks first when there are many, or when something about them is unusual.
func (w *Web) replay(writer http.ResponseWriter, request *http.Request) error {
	if err := request.ParseForm(); err != nil {
		return store.ErrNotFound
	}

	values := request.PostForm

	again, err := w.count(request.Context(), values)
	if err != nil {
		return err
	}

	if values.Get("newest") == "" && (values.Get("all") != "" || again.elsewhere+again.unsigned > 0 || again.sent == 0) {
		return redirect(writer, request, replayPath+"?"+values.Encode())
	}

	if _, err := w.store.Replay(request.Context(), &again.filter, again.newest, again.target.ID); err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	return redirect(writer, request, back(values)+anchor(values))
}

func anchor(values url.Values) string {
	if values.Get("from") == "request" {
		return "#deliveries"
	}

	return ""
}

// showDelete asks before requests are deleted.
func (w *Web) showDelete(writer http.ResponseWriter, request *http.Request) error {
	query := request.URL.Query()

	newest, err := w.store.Newest(request.Context())
	if err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	chosen := choiceOf(query)
	waiting := chosen
	waiting.Show = store.ShowWaiting

	found, err := w.counts(request.Context(), newest, &chosen, &waiting)
	if err != nil {
		return err
	}

	shown := confirmation{
		Text: counted(found[0], "request is deleted.", "requests are deleted."),
		Do:   "Delete", Path: deletePath, Back: back(query), Idle: found[0] == 0, Fields: fieldsOf(query, newest),
	}

	if found[1] > 0 && (chosen.Show == store.ShowAll || chosen.Show == store.ShowWaiting) {
		shown.Notes = append(shown.Notes, counted(found[1], "request still waits for a target.", "requests still wait for a target."))
	}

	return w.show(writer, "confirm", page{Title: "Delete requests", Section: requestsPage, Data: shown})
}

func (w *Web) deleteRequests(writer http.ResponseWriter, request *http.Request) error {
	if err := request.ParseForm(); err != nil {
		return store.ErrNotFound
	}

	values := request.PostForm

	newest := parseID(values.Get("newest"))
	if newest == 0 {
		return redirect(writer, request, deletePath+"?"+values.Encode())
	}

	chosen := choiceOf(values)
	if _, err := w.store.Delete(request.Context(), &chosen, newest); err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	values.Del("from")

	return redirect(writer, request, back(values))
}
