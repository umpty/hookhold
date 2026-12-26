package web

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/umpty/hookhold/internal/signature"
	"github.com/umpty/hookhold/internal/store"
)

const (
	pageLength = 50
	liveEvery  = time.Second
	liveIdle   = 25 * time.Second
	liveWrite  = 10 * time.Second
	maxSearch  = 200

	requestsPage = "requests"
)

type listPage struct {
	Filter  store.Filter
	Inboxes []store.InboxState
	Page    store.Page
	Older   string
	// Live is set when the page shows the newest requests.
	Live  bool
	First bool
	Full  bool
	Shows []choice
	// Targets are where the requests can be sent again. They are only known when one inbox is chosen.
	Targets []store.TargetState
	// Preferred is the target that is offered first.
	Preferred int64
}

type choice struct {
	Value string
	Label string
}

func shows() []choice {
	return []choice{
		{string(store.ShowAll), "All"},
		{string(store.ShowWaiting), "Waiting"},
		{string(store.ShowFailed), "Failed"},
		{string(store.ShowUnsigned), "Bad signature"},
	}
}

func filterOf(values url.Values) store.Filter {
	return store.Filter{InboxID: parseID(values.Get("inbox")), Show: store.Show(values.Get("show")), Text: cut(values.Get("q"), maxSearch)}
}

func cut(text string, length int) string {
	return text[:min(len(text), length)]
}

func queryOf(filter *store.Filter) url.Values {
	values := url.Values{}
	if filter.InboxID != 0 {
		values.Set("inbox", strconv.FormatInt(filter.InboxID, 10))
	}

	if filter.Show != "" {
		values.Set("show", string(filter.Show))
	}

	if filter.Text != "" {
		values.Set("q", filter.Text)
	}

	return values
}

func queryEscape(text string) string { return url.QueryEscape(text) }

func (w *Web) showRequests(writer http.ResponseWriter, request *http.Request) error {
	ctx := request.Context()
	filter := filterOf(request.URL.Query())
	before := parseID(request.URL.Query().Get("before"))

	inboxes, err := w.store.Inboxes(ctx)
	if err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	if len(inboxes) == 0 {
		return redirect(writer, request, "/inboxes")
	}

	list, err := w.store.List(ctx, &filter, before, pageLength)
	if err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	usage, err := w.store.Usage(ctx)
	if err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	content := listPage{
		Filter: filter, Inboxes: inboxes, Page: list, Live: before == 0 && filter.Text == "", Shows: shows(), Full: usage.Full,
		First: before == 0 && len(queryOf(&filter)) == 0 && len(list.Requests) == 0,
	}

	if content.Targets, err = w.store.Targets(ctx, filter.InboxID); err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	content.Preferred = preferred(content.Targets, filter.Show)

	if list.Before != 0 {
		older := queryOf(&filter)
		older.Set("before", strconv.FormatInt(list.Before, 10))
		content.Older = "/?" + older.Encode()
	}

	return w.show(writer, requestsPage, page{Title: "Requests", Section: requestsPage, Data: content})
}

// preferred finds the target where the shown requests failed or wait.
func preferred(targets []store.TargetState, show store.Show) int64 {
	for index := range targets {
		if show == store.ShowFailed && targets[index].Failed > 0 || show == store.ShowWaiting && targets[index].Waiting > 0 {
			return targets[index].ID
		}
	}

	return 0
}

type requestPage struct {
	Request  store.Request
	Line     []span
	Headers  []headerLine
	Hidden   bool
	Revealed bool
	Body     view
	// Now is what the signature check says with the present settings, when that differs from the time of arrival.
	Now        signature.Result
	Deliveries []store.DeliveryState
	Targets    []store.TargetState
}

func (w *Web) showRequest(writer http.ResponseWriter, request *http.Request) error {
	ctx := request.Context()

	found, content, err := w.load(request)
	if err != nil {
		return err
	}

	inbox, err := w.store.Inbox(ctx, found.InboxID)
	if err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	shown := requestPage{Request: found, Body: viewOf(content.Body, request.URL.Query().Get("view"))}

	wanted := masked
	if request.URL.Query().Get("show") == "all" {
		wanted, shown.Revealed = revealed, true
	}

	shown.Line, shown.Headers = headerLines(content.Head, wanted)
	shown.Hidden = maskQuery(found.Path, masked) != found.Path

	for _, line := range shown.Headers {
		shown.Hidden = shown.Hidden || line.Hidden
	}

	shown.Now = checkAgain(&inbox, &found, &content)

	if shown.Deliveries, err = w.store.Deliveries(ctx, found.ID); err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	if shown.Targets, err = w.store.Targets(ctx, found.InboxID); err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	return w.show(writer, "request", page{Title: found.Method + " " + plainText(maskQuery(found.Path, masked)), Section: requestsPage, Data: shown})
}

// checkAgain returns what the present settings say about the signature when that is something else than at the arrival.
func checkAgain(inbox *store.Inbox, found *store.Request, content *store.Content) signature.Result {
	parsed, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(content.Head)))
	if err != nil {
		return ""
	}

	now := inbox.Scheme.Check(parsed.Header, content.Body, found.ReceivedAt)
	if now == found.Signature {
		return ""
	}

	return now
}

func (w *Web) load(request *http.Request) (store.Request, store.Content, error) {
	found, err := w.store.Request(request.Context(), request.PathValue("uid"))
	if err != nil {
		return found, store.Content{}, err //nolint:wrapcheck // the storage says what it was doing
	}

	content, err := w.store.Content(request.Context(), found.ID)

	return found, content, err //nolint:wrapcheck // the storage says what it was doing
}

func (w *Web) sendBody(writer http.ResponseWriter, request *http.Request) error {
	found, content, err := w.load(request)
	if err != nil {
		return err
	}

	return sendFile(writer, "hookhold-"+found.UID+".body", content.Body)
}

func (w *Web) sendRaw(writer http.ResponseWriter, request *http.Request) error {
	found, content, err := w.load(request)
	if err != nil {
		return err
	}

	return sendFile(writer, "hookhold-"+found.UID+".http", content.Head, content.Body)
}

// sendFile sends bytes of a stranger. The type and the policy keep a browser from ever showing them.
func sendFile(writer http.ResponseWriter, name string, parts ...[]byte) error {
	header := writer.Header()
	header.Set("Content-Type", "application/octet-stream")
	header.Set("Content-Disposition", `attachment; filename="`+name+`"`)
	header.Set("Content-Security-Policy", "default-src 'none'; sandbox")

	var length int
	for _, part := range parts {
		length += len(part)
	}

	header.Set("Content-Length", strconv.Itoa(length))

	for _, part := range parts {
		say(writer, string(part))
	}

	return nil
}

// live tells an open page when something changed. The page then loads itself again.
func (w *Web) live(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Content-Type", "text/event-stream")
	writer.Header().Set("X-Accel-Buffering", "no")

	ctx, cancel := context.WithCancel(request.Context())
	defer cancel()

	go func() {
		defer cancel()

		select {
		case <-w.stop:
		case <-ctx.Done():
		}
	}()

	for text := "retry: 3000\n\n"; text != "" && push(writer, text); text = w.nextEvent(ctx) {
		if valid, err := w.store.UseSession(ctx, w.secret(request)); err != nil || !valid {
			return
		}
	}
}

// nextEvent waits for a change, but not for ever, and returns nothing when the connection ends.
func (w *Web) nextEvent(ctx context.Context) string {
	changed := w.store.Changed.Next()

	if !pause(ctx, liveEvery, nil) {
		return ""
	}

	started := time.Now()

	if !pause(ctx, liveIdle, changed) {
		return ""
	}

	if time.Since(started) >= liveIdle {
		return ": still here\n\n"
	}

	return "event: change\ndata:\n\n"
}

// pause waits for a time or for a signal. It returns false when the context ends first.
func pause(ctx context.Context, duration time.Duration, signal <-chan struct{}) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()

	select {
	case <-timer.C:
	case <-signal:
	case <-ctx.Done():
		return false
	}

	return true
}

func push(writer http.ResponseWriter, text string) bool {
	control := http.NewResponseController(writer)
	if err := control.SetWriteDeadline(time.Now().Add(liveWrite)); err != nil {
		return false
	}

	if _, err := io.WriteString(writer, text); err != nil {
		return false
	}

	return control.Flush() == nil
}

func onOneLine(text string) string {
	return strings.Join(strings.Fields(text), " ")
}
