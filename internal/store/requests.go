package store

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/umpty/hookhold/internal/signature"
)

const (
	searchWindow = 1000
	searchTime   = 2 * time.Second
)

// Show limits a list to requests in one situation.
type Show string

// The situations.
const (
	ShowAll      Show = ""
	ShowWaiting  Show = "waiting"
	ShowFailed   Show = "failed"
	ShowUnsigned Show = "unsigned"
)

// Filter chooses requests.
type Filter struct {
	// InboxID limits to one inbox, zero means all.
	InboxID int64
	Show    Show
	// Text has to be in the head or the body, byte for byte.
	Text string
	// TargetID limits what waits or failed to one target, zero means any.
	TargetID int64
	// Signed leaves out what has a bad signature, apart from the accepted ones.
	Signed   bool
	Accepted []int64
	// UIDs limits to chosen requests, nil means any.
	UIDs []string
}

// Request is a stored webhook without its content.
type Request struct {
	ID         int64
	UID        string
	InboxID    int64
	InboxName  string
	ReceivedAt time.Time
	Sender     string
	Method     string
	Path       string
	Size       int64
	Signature  signature.Result
	Event      string
	// Repeats is the identifier of the first webhook with the same event.
	Repeats string

	Waiting   int
	Failed    int
	Delivered int
	Skipped   int
}

// Content is what came in, byte for byte.
type Content struct {
	Head []byte
	Body []byte
}

// Page is a part of a list, newest first.
type Page struct {
	Requests []Request
	// Before continues the list with older ones. It is zero at the end.
	Before int64
	// SearchedTo is set when a search stopped early because it took too long. It continues at Before.
	SearchedTo time.Time
}

const requestColumns = `r.id, r.uid, r.inbox_id, i.name, r.received_at, r.sender, r.method, r.path, r.size, r.signature, r.event,
	coalesce((SELECT uid FROM requests WHERE id = r.repeats), ''),
	(SELECT count(*) FROM deliveries WHERE request_id = r.id AND current = 1 AND state = 'waiting'),
	(SELECT count(*) FROM deliveries WHERE request_id = r.id AND current = 1 AND state = 'failed'),
	(SELECT count(*) FROM deliveries WHERE request_id = r.id AND current = 1 AND state = 'delivered'),
	(SELECT count(*) FROM deliveries WHERE request_id = r.id AND current = 1 AND state = 'skipped')
	FROM requests r JOIN inboxes i ON i.id = r.inbox_id AND i.deleted = 0`

func scanRequest(scan func(...any) error) (Request, error) {
	var (
		request  Request
		received int64
	)

	err := scan(&request.ID, &request.UID, &request.InboxID, &request.InboxName, &received, &request.Sender, &request.Method,
		&request.Path, &request.Size, &request.Signature, &request.Event, &request.Repeats,
		&request.Waiting, &request.Failed, &request.Delivered, &request.Skipped)
	request.ReceivedAt = fromStamp(received)

	return request, wrap("request", err)
}

func (f *Filter) conditions() (conditions []string, arguments []any) {
	add := func(condition string, values ...any) {
		conditions = append(conditions, condition)
		arguments = append(arguments, values...)
	}

	if f.InboxID != 0 {
		add("r.inbox_id = ?", f.InboxID)
	}

	if f.UIDs != nil {
		values := make([]any, 0, len(f.UIDs))
		for _, uid := range f.UIDs {
			values = append(values, uid)
		}

		add("r.uid IN (NULL"+strings.Repeat(", ?", len(f.UIDs))+")", values...)
	}

	if f.Signed {
		values := make([]any, 0, len(f.Accepted))
		for _, id := range f.Accepted {
			values = append(values, id)
		}

		add("(r.signature IN ('valid', 'unchecked') OR r.id IN (NULL"+strings.Repeat(", ?", len(values))+"))", values...)
	}

	f.addShow(add)

	if f.Text != "" {
		add("EXISTS (SELECT 1 FROM contents WHERE request_id = r.id AND (instr(body, ?) > 0 OR instr(head, ?) > 0))", []byte(f.Text), []byte(f.Text))
	}

	return conditions, arguments
}

func (f *Filter) addShow(add func(string, ...any)) {
	switch f.Show {
	case ShowAll:
	case ShowWaiting:
		add("r.id IN (SELECT request_id FROM deliveries WHERE state = 'waiting' AND ? IN (0, target_id))", f.TargetID)
	case ShowFailed:
		add("r.id IN (SELECT request_id FROM deliveries WHERE state = 'failed' AND current = 1 AND ? IN (0, target_id))", f.TargetID)
	case ShowUnsigned:
		add("r.signature NOT IN ('valid', 'unchecked')")
	default:
		add("0")
	}
}

func (f *Filter) query(columns string, more ...string) (query string, arguments []any) {
	conditions, arguments := f.conditions()

	return columns + " WHERE " + strings.Join(append(append([]string{"1"}, conditions...), more...), " AND "), arguments
}

// List returns the newest requests that fit, older than before when that is not zero.
func (s *Store) List(ctx context.Context, filter *Filter, before int64, limit int) (Page, error) {
	if before == 0 {
		if err := s.read.QueryRowContext(ctx, "SELECT coalesce(max(id), 0) + 1 FROM requests").Scan(&before); err != nil {
			return Page{}, wrap("list", err)
		}
	}

	if filter.Text == "" {
		return s.between(ctx, filter, 0, before, limit)
	}

	return s.search(ctx, filter, before, limit)
}

// search looks at a part at a time, so that it ends in time on any amount of data.
func (s *Store) search(ctx context.Context, filter *Filter, before int64, limit int) (Page, error) {
	var found Page

	started := s.options.Now()

	for before > 1 {
		missing := limit - len(found.Requests)
		if missing == 0 {
			found.Before = before

			return found, nil
		}

		from := max(before-searchWindow, 0)

		page, err := s.between(ctx, filter, from, before, missing)
		if err != nil {
			return Page{}, err
		}

		found.Requests = append(found.Requests, page.Requests...)
		if page.Before != 0 {
			found.Before = page.Before

			return found, nil
		}

		before = from

		if before > 1 && s.options.Now().Sub(started) > searchTime {
			found.Before = before
			found.SearchedTo, err = s.timeOf(ctx, before)

			return found, err
		}
	}

	return found, nil
}

func (s *Store) timeOf(ctx context.Context, id int64) (time.Time, error) {
	var at int64

	err := s.read.QueryRowContext(ctx, "SELECT coalesce((SELECT received_at FROM requests WHERE id >= ? ORDER BY id LIMIT 1), 1)", id).Scan(&at)

	return fromStamp(at), wrap("search", err)
}

func (s *Store) between(ctx context.Context, filter *Filter, from, before int64, limit int) (Page, error) {
	query, arguments := filter.query("SELECT "+requestColumns, "r.id >= ?", "r.id < ?")

	rows, err := s.read.QueryContext(ctx, query+" ORDER BY r.id DESC LIMIT ?", append(arguments, from, before, limit+1)...)
	if err != nil {
		return Page{}, wrap("list", err)
	}

	requests, err := collectRows(rows, scanRequest)
	if err != nil || len(requests) <= limit {
		return Page{Requests: requests}, err
	}

	return Page{Requests: requests[:limit], Before: requests[limit-1].ID}, nil
}

// Request finds a webhook by its identifier.
func (s *Store) Request(ctx context.Context, uid string) (Request, error) {
	return scanRequest(s.read.QueryRowContext(ctx, "SELECT "+requestColumns+" WHERE r.uid = ?", uid).Scan)
}

// Content returns what came in.
func (s *Store) Content(ctx context.Context, id int64) (Content, error) {
	var content Content

	err := s.read.QueryRowContext(ctx, "SELECT head, body FROM contents WHERE request_id = ?", id).Scan(&content.Head, &content.Body)

	return content, wrap("content", err)
}

// Unsigned lists what the filter finds with a bad signature up to a number, as much as one inbox can hold.
func (s *Store) Unsigned(ctx context.Context, filter *Filter, newest int64) ([]Request, error) {
	query, arguments := filter.query("SELECT r.id, r.received_at, r.signature FROM requests r",
		"r.signature NOT IN ('valid', 'unchecked')", "r.id <= ?")

	rows, err := s.read.QueryContext(ctx, query+" ORDER BY r.id LIMIT ?", append(arguments, newest, unsignedCount)...)
	if err != nil {
		return nil, wrap("bad signatures", err)
	}

	return collectRows(rows, func(scan func(...any) error) (Request, error) {
		var (
			request  Request
			received int64
		)

		err := scan(&request.ID, &received, &request.Signature)
		request.ReceivedAt = fromStamp(received)

		return request, wrap("bad signatures", err)
	})
}

// Newest returns the number of the latest webhook, which fixes what a filter means while more arrive.
func (s *Store) Newest(ctx context.Context) (int64, error) {
	var id sql.NullInt64

	err := s.read.QueryRowContext(ctx, "SELECT max(id) FROM requests").Scan(&id)

	return id.Int64, wrap("newest", err)
}
