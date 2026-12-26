package forward

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"

	"github.com/umpty/hookhold/internal/store"
)

// The reasons why a webhook cannot be sent at all.
var (
	ErrPath    = errors.New("the path climbs out of the address of the target")
	errAddress = errors.New("the address of the target is damaged")
)

const (
	idHeader      = "Hookhold-Id"
	attemptHeader = "Hookhold-Attempt"
	replayHeader  = "Hookhold-Replay"
	ownPrefix     = "Hookhold-"
	decodings     = 3
)

// build makes the request for a target out of what came in.
func build(ctx context.Context, target *store.Target, delivery *store.Delivery) (*http.Request, error) {
	address, err := addressOf(target, delivery.Path)
	if err != nil {
		return nil, err
	}

	header, err := Headers(delivery)
	if err != nil {
		return nil, err
	}

	request, err := http.NewRequestWithContext(ctx, delivery.Method, "", bodyOf(delivery.Body))
	if err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}

	if user := address.User; user != nil {
		password, _ := user.Password()
		request.Header = http.Header{}
		request.SetBasicAuth(user.Username(), password)
		header["Authorization"] = request.Header["Authorization"]
		address.User = nil
	}

	request.URL, request.Host, request.Header = address, address.Host, header
	request.ContentLength = int64(len(delivery.Body))

	// With this the transport would send the webhook a second time by itself when a connection breaks,
	// if it carries an Idempotency-Key. Nobody would know of it.
	request.GetBody = nil

	return request, nil
}

func bodyOf(body []byte) io.Reader {
	if len(body) == 0 {
		return http.NoBody
	}

	return bytes.NewReader(body)
}

func addressOf(target *store.Target, came string) (*url.URL, error) {
	address, err := url.Parse(target.URL)
	if err != nil {
		return nil, errAddress
	}

	path, query, asked := strings.Cut(came, "?")

	if target.PassPath && path != "" {
		if climbs(path) {
			return nil, ErrPath
		}

		plain, err := url.PathUnescape(path)
		if err != nil {
			return nil, ErrPath
		}

		base := strings.TrimSuffix(address.EscapedPath(), "/")
		address.Path = strings.TrimSuffix(address.Path, "/") + plain
		address.RawPath = base + path
	}

	switch {
	case address.RawQuery == "":
		address.RawQuery, address.ForceQuery = query, asked
	case query != "":
		address.RawQuery += "&" + query
	}

	return address, nil
}

// climbs finds dot segments in every spelling that some server may understand, also those that are encoded twice.
func climbs(path string) bool {
	for range decodings {
		for segment := range strings.FieldsFuncSeq(path, func(letter rune) bool { return letter == '/' || letter == '\\' }) {
			segment, _, _ = strings.Cut(segment, ";")
			if segment == "." || segment == ".." {
				return true
			}
		}

		plain, err := url.PathUnescape(path)
		if err != nil {
			return true
		}

		path = plain
	}

	return false
}

// Headers returns what a target gets: the headers as they came, without those that only concern the connection
// to this server, and without those that a proxy sets and the program behind it believes.
func Headers(delivery *store.Delivery) (http.Header, error) {
	came, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(delivery.Head)))
	if err != nil {
		return nil, fmt.Errorf("the stored head: %w", err)
	}

	header := came.Header
	for _, line := range header.Values("Connection") {
		for name := range strings.SplitSeq(line, ",") {
			header.Del(textproto.TrimString(name))
		}
	}

	for name := range header {
		if ours(name) {
			header.Del(name)
		}
	}

	if header.Get("User-Agent") == "" {
		header.Set("User-Agent", "hookhold")
	}

	header.Set(idHeader, delivery.UID)
	header.Set(attemptHeader, strconv.Itoa(delivery.Attempt))

	if delivery.Replay {
		header.Set(replayHeader, "true")
	}

	return header, nil
}

func ours(name string) bool {
	switch name {
	case "Connection", "Keep-Alive", "Te", "Trailer", "Transfer-Encoding", "Upgrade", "Expect", "Host", "Content-Length",
		"Accept-Encoding", "Forwarded", "X-Real-Ip", "Via", "X-Client-Ip", "True-Client-Ip", "Cf-Connecting-Ip", "X-Original-Url", "X-Rewrite-Url":
		return true
	default:
		return strings.HasPrefix(name, "X-Forwarded-") || strings.HasPrefix(name, "Proxy-") || strings.HasPrefix(name, ownPrefix)
	}
}
