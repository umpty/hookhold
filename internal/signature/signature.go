// Package signature decides whether a webhook was signed by the provider it claims to come from.
package signature

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Provider names a way of signing.
type Provider string

// The providers. None means that nothing is checked.
const (
	None     Provider = ""
	Stripe   Provider = "stripe"
	GitHub   Provider = "github"
	Shopify  Provider = "shopify"
	Slack    Provider = "slack"
	Standard Provider = "standard"
)

// Result is what a check found.
type Result string

// The results of a check.
const (
	Unchecked Result = "unchecked"
	Valid     Result = "valid"
	Missing   Result = "missing"
	Wrong     Result = "wrong"
	Expired   Result = "expired"
)

// Tolerance is how far the time in a signature may be from the time of arrival.
const Tolerance = 5 * time.Minute

const (
	secretPrefix  = "whsec_"
	publicPrefix  = "whpk_"
	privatePrefix = "whsk_"
)

// The reasons to refuse a scheme.
var (
	ErrProvider = errors.New("unknown provider")
	ErrNoSecret = errors.New("a secret is needed to check signatures")
	ErrSecret   = errors.New("the secret has to be the base64 text that the provider shows, starting with whsec_ or whpk_")
	ErrPrivate  = errors.New("this is the private key of the sender, the check needs the public key, which starts with whpk_")
)

// Scheme is how the webhooks of one inbox are signed. Any of the secrets may fit, so that one can be replaced.
type Scheme struct {
	Provider Provider
	Secrets  []string
	// Endpoint is the identifier that a sender with a public key gave to this address. Only Standard uses it.
	Endpoint string
}

// Providers lists the providers that can be checked.
func Providers() []Provider {
	return []Provider{Stripe, GitHub, Shopify, Slack, Standard}
}

// Validate tells whether the scheme can be used.
func (s Scheme) Validate() error {
	switch s.Provider {
	case None:
		return nil
	case Stripe, GitHub, Shopify, Slack, Standard:
	default:
		return fmt.Errorf("%w: %q", ErrProvider, s.Provider)
	}

	if len(s.Secrets) == 0 {
		return ErrNoSecret
	}

	if s.Provider != Standard {
		return nil
	}

	for _, secret := range s.Secrets {
		if err := validateStandard(secret); err != nil {
			return err
		}
	}

	return nil
}

func validateStandard(secret string) error {
	if strings.HasPrefix(secret, privatePrefix) {
		return ErrPrivate
	}

	key, public, err := standardKey(secret)
	if err != nil || len(key) == 0 || public && len(key) != ed25519.PublicKeySize {
		return ErrSecret
	}

	return nil
}

func standardKey(secret string) (key []byte, public bool, err error) {
	encoded, public := strings.CutPrefix(secret, publicPrefix)
	key, err = decode(strings.TrimPrefix(encoded, secretPrefix))

	return key, public, err
}

// Check compares the signature in the headers with the body.
func (s Scheme) Check(header http.Header, body []byte, arrived time.Time) Result {
	switch s.Provider {
	case None:
		return Unchecked
	case Stripe:
		return s.checkStripe(header, body, arrived)
	case GitHub:
		return s.checkBody(header, "X-Hub-Signature-256", func(value string) ([]byte, error) {
			digest, found := strings.CutPrefix(value, "sha256=")
			if !found {
				return nil, hex.ErrLength
			}

			return hex.DecodeString(digest)
		}, body)
	case Shopify:
		return s.checkBody(header, "X-Shopify-Hmac-Sha256", decode, body)
	case Slack:
		return s.checkSlack(header, body, arrived)
	case Standard:
		return s.checkStandard(header, body, arrived)
	default:
		return Wrong
	}
}

func (s Scheme) checkBody(header http.Header, name string, parse func(string) ([]byte, error), body []byte) Result {
	value, found := only(header, name)
	if !found {
		return Missing
	}

	digest, err := parse(value)
	if err != nil {
		return Wrong
	}

	return s.fits([][]byte{digest}, body)
}

func (s Scheme) checkStripe(header http.Header, body []byte, arrived time.Time) Result {
	value, found := only(header, "Stripe-Signature")
	if !found {
		return Missing
	}

	var (
		stamp   string
		digests [][]byte
	)

	for part := range strings.SplitSeq(value, ",") {
		switch name, content, _ := strings.Cut(strings.TrimSpace(part), "="); name {
		case "t":
			stamp = content
		case "v1":
			if digest, err := hex.DecodeString(content); err == nil {
				digests = append(digests, digest)
			}
		default:
		}
	}

	return s.fresh(stamp, arrived, func() Result { return s.fits(digests, []byte(stamp+"."), body) })
}

func (s Scheme) checkSlack(header http.Header, body []byte, arrived time.Time) Result {
	value, signed := only(header, "X-Slack-Signature")
	stamp, dated := only(header, "X-Slack-Request-Timestamp")

	if !signed || !dated {
		return Missing
	}

	encoded, found := strings.CutPrefix(value, "v0=")

	digest, err := hex.DecodeString(encoded)
	if !found || err != nil {
		return Wrong
	}

	return s.fresh(stamp, arrived, func() Result {
		return s.fits([][]byte{digest}, []byte("v0:"+stamp+":"), body)
	})
}

func (s Scheme) checkStandard(header http.Header, body []byte, arrived time.Time) Result {
	identifier, named := standardHeader(header, "Id")
	stamp, dated := standardHeader(header, "Timestamp")
	value, signed := standardHeader(header, "Signature")

	if !named || !dated || !signed {
		return Missing
	}

	content := append([]byte(identifier+"."+stamp+"."), body...)

	return s.fresh(stamp, arrived, func() Result {
		for part := range strings.FieldsSeq(value) {
			version, encoded, _ := strings.Cut(part, ",")

			signature, err := decode(encoded)
			if err != nil {
				continue
			}

			for _, secret := range s.Secrets {
				if s.fitsStandard(version, secret, signature, content) {
					return Valid
				}
			}
		}

		return Wrong
	})
}

func (s Scheme) fitsStandard(version, secret string, signature, content []byte) bool {
	key, public, err := standardKey(secret)
	if err != nil || public != (version != "v1") || public && len(key) != ed25519.PublicKeySize {
		return false
	}

	switch version {
	case "v1":
		return hmac.Equal(signature, digest(key, content))
	case "v1a":
		return ed25519.Verify(key, content, signature)
	case "v2a":
		if s.Endpoint == "" {
			return false
		}

		sum := sha256.Sum256(append([]byte(s.Endpoint+"."), content...))

		return ed25519.Verify(key, sum[:], signature)
	default:
		return false
	}
}

// fresh reports Expired only for a signature that fits, because a forged one says nothing about the clock.
func (Scheme) fresh(stamp string, arrived time.Time, check func() Result) Result {
	seconds, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil {
		return Wrong
	}

	result := check()
	if result == Valid && arrived.Sub(time.Unix(seconds, 0)).Abs() > Tolerance {
		return Expired
	}

	return result
}

func (s Scheme) fits(digests [][]byte, content ...[]byte) Result {
	for _, secret := range s.Secrets {
		want := digest([]byte(secret), content...)

		for _, got := range digests {
			if hmac.Equal(got, want) {
				return Valid
			}
		}
	}

	return Wrong
}

// Event returns the identifier that the provider gave to the event, which is the same when it is sent again.
// It is empty when there is none.
func (s Scheme) Event(header http.Header, body []byte) string {
	switch s.Provider {
	case Stripe:
		var event struct {
			ID string `json:"id"`
		}

		if json.Unmarshal(body, &event) != nil {
			return ""
		}

		return event.ID
	case Slack:
		var event struct {
			ID string `json:"event_id"` //nolint:tagliatelle // the name is given by Slack
		}

		if json.Unmarshal(body, &event) != nil {
			return ""
		}

		return event.ID
	case GitHub:
		return header.Get("X-Github-Delivery")
	case Shopify:
		return header.Get("X-Shopify-Webhook-Id")
	case Standard:
		identifier, _ := standardHeader(header, "Id")

		return identifier
	case None:
	}

	return ""
}

// Challenge returns what Slack wants to have repeated when an address is entered there.
func (s Scheme) Challenge(body []byte) (string, bool) {
	if s.Provider != Slack {
		return "", false
	}

	var message struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
	}

	if json.Unmarshal(body, &message) != nil || message.Type != "url_verification" {
		return "", false
	}

	return message.Challenge, true
}

// only returns the value of a header that is there exactly once. A second one could be read by another program.
func only(header http.Header, name string) (string, bool) {
	values := header.Values(name)
	if len(values) != 1 {
		return "", false
	}

	return strings.TrimSpace(values[0]), true
}

func standardHeader(header http.Header, name string) (string, bool) {
	if value, found := only(header, "Webhook-"+name); found {
		return value, true
	}

	return only(header, "Svix-"+name)
}

func digest(key []byte, content ...[]byte) []byte {
	mac := hmac.New(sha256.New, key)
	for _, part := range content {
		mac.Write(part)
	}

	return mac.Sum(nil)
}

func decode(text string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(text) //nolint:wrapcheck // the callers only ask whether it worked
}
