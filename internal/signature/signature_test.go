package signature_test

import (
	"encoding/base64"
	"errors"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/umpty/hookhold/internal/assert"
	"github.com/umpty/hookhold/internal/signature"
)

const (
	event   = `{"id":"evt_example","amount":4900}`
	created = `{"type":"contact.created","timestamp":"2022-11-03T20:26:10.344522Z",` +
		`"data":{"id":"1f81eb52-5198-4599-803e-771906343485"}}`
	publicKey = "whpk_uWKK13PfwqyOgrqT0OrWKcS2uVD7e89+oUKnkoPjx7w="
	endpoint  = "ep_2fVZdC8Kx9TR4ZoCqHWt3NnLgRb"
	made      = 1700000000
	message   = "msg_example"
	signedBy  = "webhook-signature"
)

type example struct {
	name   string
	scheme signature.Scheme
	header map[string]string
	signed string
	body   string
	time   int64
	event  string
}

func shared() string {
	return "whsec_" + base64.StdEncoding.EncodeToString([]byte("an example that is no secret at all"))
}

// The examples are printed in the documentation of the provider, or were made with its own library for Python.
func examples() []example {
	return []example{
		{
			name:   "GitHub, documentation",
			scheme: signature.Scheme{Provider: signature.GitHub, Secrets: []string{"It's a Secret to Everybody"}},
			header: map[string]string{
				"X-Hub-Signature-256": "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17",
				"X-GitHub-Delivery":   "72d3162e-cc78-11e3-81ab-4c9367dc0958",
			},
			signed: "X-Hub-Signature-256",
			body:   "Hello, World!",
			event:  "72d3162e-cc78-11e3-81ab-4c9367dc0958",
		},
		{
			name:   "Slack, library",
			scheme: signature.Scheme{Provider: signature.Slack, Secrets: []string{"slack_example"}},
			header: map[string]string{
				"X-Slack-Request-Timestamp": "1700000000",
				"X-Slack-Signature":         "v0=35104540cfb3870bfc86859f108984effd8193bcbe3867637b3cecb60023d0ae",
			},
			signed: "X-Slack-Signature",
			body:   event,
			time:   made,
		},
		{
			name:   "Stripe, library",
			scheme: signature.Scheme{Provider: signature.Stripe, Secrets: []string{"whsec_example"}},
			header: map[string]string{
				"Stripe-Signature": "t=1700000000,v1=82a3da92d03cb19e48946c194bad9230624634737f554b8b7a31103685e5a35a,v0=00",
			},
			signed: "Stripe-Signature",
			body:   event,
			time:   made,
			event:  "evt_example",
		},
		{
			name:   "Shopify, library",
			scheme: signature.Scheme{Provider: signature.Shopify, Secrets: []string{"shopify_example"}},
			header: map[string]string{
				"X-Shopify-Hmac-SHA256": "Y9dYaZMFuRfddLafVXj6crcVlsxKQtnYwmUOrDEJoZo=",
				"X-Shopify-Webhook-Id":  "b54557e4-bdd9-4b37-8a5f-bf7d70bcd043",
			},
			signed: "X-Shopify-Hmac-SHA256",
			body:   event,
			event:  "b54557e4-bdd9-4b37-8a5f-bf7d70bcd043",
		},
		{
			name:   "Standard, library",
			scheme: signature.Scheme{Provider: signature.Standard, Secrets: []string{shared()}},
			header: map[string]string{
				"webhook-id":        message,
				"webhook-timestamp": "1700000000",
				signedBy:            "v1,5c9Cnd74DogrpxKfK+al4z3yHhqty83l0t9mLB08B6U=",
			},
			signed: signedBy,
			body:   event,
			time:   made,
			event:  message,
		},
		{
			name:   "Standard, older names",
			scheme: signature.Scheme{Provider: signature.Standard, Secrets: []string{shared()}},
			header: map[string]string{
				"svix-id":        message,
				"svix-timestamp": "1700000000",
				"svix-signature": "v1a,AAAA v1,!! v1,5c9Cnd74DogrpxKfK+al4z3yHhqty83l0t9mLB08B6U=",
			},
			signed: "svix-signature",
			body:   event,
			time:   made,
			event:  message,
		},
		{
			name:   "Standard with a public key, specification",
			scheme: signature.Scheme{Provider: signature.Standard, Secrets: []string{publicKey}, Endpoint: endpoint},
			header: map[string]string{
				"webhook-id":        "msg_2KWPBgLlAfxdpx2AI54pPJ85f4W",
				"webhook-timestamp": "1674087231",
				signedBy:            "v2a,kG9XaxZjAEpKB8KeQQb5G1Xp73YH5Rf5gxoWe7cg1kYMiyspdtZXe9w+dAwKeOurAwxfqmlOG/QR4m9s37DzAg==",
			},
			signed: signedBy,
			body:   created,
			time:   1674087231,
			event:  "msg_2KWPBgLlAfxdpx2AI54pPJ85f4W",
		},
	}
}

func headers(values map[string]string) http.Header {
	header := http.Header{}
	for name, value := range values {
		header.Set(name, value)
	}

	return header
}

func TestAcceptsWhatProvidersSign(t *testing.T) {
	t.Parallel()

	for _, test := range examples() {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			if err := test.scheme.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}

			header := headers(test.header)
			at := time.Unix(test.time, 0)
			check := func(what string, scheme signature.Scheme, header http.Header, body string, at time.Time, want signature.Result) {
				t.Helper()

				if got := scheme.Check(header, []byte(body), at); got != want {
					t.Errorf("%s: %s, want %s", what, got, want)
				}
			}

			check("as signed", test.scheme, header, test.body, at, signature.Valid)
			check("just in time", test.scheme, header, test.body, at.Add(-signature.Tolerance), signature.Valid)
			check("other body", test.scheme, header, test.body+" ", at, signature.Wrong)

			if got := test.scheme.Event(header, []byte(test.body)); got != test.event {
				t.Errorf("event = %q, want %q", got, test.event)
			}

			if test.time != 0 {
				check("too late", test.scheme, header, test.body, at.Add(signature.Tolerance+time.Second), signature.Expired)
				check("too early", test.scheme, header, test.body, at.Add(-signature.Tolerance-time.Second), signature.Expired)
				check("late and forged", test.scheme, header, test.body+" ", at.Add(time.Hour), signature.Wrong)
			}

			other := test.scheme
			other.Secrets = []string{base64.StdEncoding.EncodeToString([]byte("another"))}
			check("other secret", other, header, test.body, at, signature.Wrong)

			other.Secrets = append(other.Secrets, test.scheme.Secrets...)
			check("one of two secrets", other, header, test.body, at, signature.Valid)

			unsigned := maps.Clone(test.header)
			delete(unsigned, test.signed)
			check("no signature", test.scheme, headers(unsigned), test.body, at, signature.Missing)

			for _, nonsense := range []string{"", "x", "sha256=zz", "v0=zz", "t=1,v1=zz", "t=,v1=", "v1,", "v1a,AAAA", "v2a,AAAA"} {
				unsigned[test.signed] = nonsense
				check("signature "+nonsense, test.scheme, headers(unsigned), test.body, at, signature.Wrong)
			}

			twice := headers(test.header)
			twice.Add(test.signed, "x")
			check("two signatures", test.scheme, twice, test.body, at, signature.Missing)
		})
	}
}

func TestPublicKeyNeedsTheRightEndpoint(t *testing.T) {
	t.Parallel()

	examples := examples()
	last := examples[len(examples)-1]

	for _, endpoint := range []string{"", "ep_other"} {
		last.scheme.Endpoint = endpoint
		if got := last.scheme.Check(headers(last.header), []byte(last.body), time.Unix(last.time, 0)); got != signature.Wrong {
			t.Errorf("endpoint %q: %s, want %s", endpoint, got, signature.Wrong)
		}
	}
}

func TestDoesNotCheckWithoutProvider(t *testing.T) {
	t.Parallel()

	var scheme signature.Scheme
	if got := scheme.Check(http.Header{}, nil, time.Now()); got != signature.Unchecked {
		t.Errorf("result = %s, want %s", got, signature.Unchecked)
	}

	if got := scheme.Event(http.Header{}, nil); got != "" {
		t.Errorf("event = %q, want none", got)
	}
}

func TestRefusesSchemesThatCannotWork(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name   string
		scheme signature.Scheme
		want   error
	}{
		{"nothing", signature.Scheme{}, nil},
		{"unknown", signature.Scheme{Provider: "other", Secrets: []string{"x"}}, signature.ErrProvider},
		{"no secret", signature.Scheme{Provider: signature.Stripe}, signature.ErrNoSecret},
		{"not base64", signature.Scheme{Provider: signature.Standard, Secrets: []string{shared(), "whsec_?"}}, signature.ErrSecret},
		{"empty", signature.Scheme{Provider: signature.Standard, Secrets: []string{"whsec_"}}, signature.ErrSecret},
		{"short public key", signature.Scheme{Provider: signature.Standard, Secrets: []string{"whpk_AAAA"}}, signature.ErrSecret},
		{"private key", signature.Scheme{Provider: signature.Standard, Secrets: []string{"whsk_AAAA"}}, signature.ErrPrivate},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			if err := test.scheme.Validate(); !errors.Is(err, test.want) {
				t.Errorf("error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestRepeatsTheChallengeOfSlack(t *testing.T) {
	t.Parallel()

	slack := signature.Scheme{Provider: signature.Slack}
	stripe := signature.Scheme{Provider: signature.Stripe}

	for _, test := range []struct {
		name   string
		scheme signature.Scheme
		body   string
		want   string
		found  bool
	}{
		{"challenge", slack, `{"type":"url_verification","challenge":"abc"}`, "abc", true},
		{"event", slack, `{"type":"event_callback","challenge":"abc"}`, "", false},
		{"no JSON", slack, `type=url_verification`, "", false},
		{"other provider", stripe, `{"type":"url_verification","challenge":"abc"}`, "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			if got, found := test.scheme.Challenge([]byte(test.body)); got != test.want || found != test.found {
				t.Errorf("Challenge = %q, %v, want %q, %v", got, found, test.want, test.found)
			}
		})
	}
}

// A header has room for a thousand signatures, and each used to cost a pass over the body.
func TestManySignaturesCostNoMoreThanFew(t *testing.T) {
	t.Parallel()

	scheme := signature.Scheme{Provider: signature.Standard, Secrets: []string{"whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"}}
	body := make([]byte, 4<<20)
	check := func(count int) time.Duration {
		header := http.Header{
			"Webhook-Id": {"x"}, "Webhook-Timestamp": {"1700000000"},
			"Webhook-Signature": {strings.Repeat("v1,5c9Cnd74DogrpxKfK+al4z3yHhqty83l0t9mLB08B6U= ", count)},
		}
		started := time.Now()

		assert.Equal(t, "result", scheme.Check(header, body, time.Unix(1700000000, 0)), signature.Wrong)

		return time.Since(started)
	}

	few := check(1) + check(1) + check(1)
	assert.True(t, "a thousand cost less than thirty times one", check(1000) < 10*few)
}
