package server_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/umpty/hookhold/internal/assert"
	"github.com/umpty/hookhold/internal/server"
)

// parse takes changes such as listen=:80 and leaves the rest at the defaults.
func parse(changes ...string) (*server.Settings, error) {
	settings, err := server.Parse(func(option string) string {
		for _, change := range changes {
			if value, found := strings.CutPrefix(change, option+"="); found {
				return value
			}
		}

		for _, setting := range server.SettingList() {
			if setting.Option == option {
				return setting.Default
			}
		}

		return ""
	})
	if err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}

	return settings, nil
}

func TestDefaultsAreSafe(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", "/x")
	t.Setenv("LOCALAPPDATA", "/x")

	settings := assert.Must(parse())(t)
	assert.Equal(t, "listen", settings.Listen, "127.0.0.1:8080")
	assert.Equal(t, "address", settings.Public.String(), "http://127.0.0.1:8080")
	assert.Equal(t, "address of the pages", settings.Admin, settings.Public)
	assert.Equal(t, "limits", []int64{settings.MaxBody, settings.MaxStorage, settings.MinFree, int64(settings.Rate)}, []int64{25 << 20, 10 << 30, 256 << 20, 50})
	assert.Equal(t, "keep", settings.Keep, 30*24*time.Hour)
	assert.Contains(t, settings.Data, "hookhold")
}

func TestReadsSettings(t *testing.T) {
	t.Parallel()

	settings := assert.Must(parse(
		"listen=:80", "url=https://hooks.example.com/", "admin-listen=127.0.0.1:81", "data=/data", "max-body=10k", "rate=7",
		"keep=90m", "max-storage=0", "min-free=3T",
	))(t)
	assert.Equal(t, "address", settings.Public.String()+" "+settings.Admin.String(), "https://hooks.example.com http://127.0.0.1:81")
	assert.Equal(t, "limits", []int64{settings.MaxBody, settings.MaxStorage, settings.MinFree, int64(settings.Rate)}, []int64{10 << 10, 0, 3 << 40, 7})
	assert.Equal(t, "keep", settings.Keep, 90*time.Minute)
	assert.Equal(t, "data", settings.Data, "/data")
}

func TestRefusesSettings(t *testing.T) {
	t.Parallel()

	const (
		plainWay = "over plain HTTP"
		noURL    = "needs an address"
		noPort   = "needs a host and a port"
		noSize   = "needs a size"
		noTime   = "needs a time"
		outside  = "is out of range"
	)

	for _, test := range []struct{ change, want string }{
		{"listen=8080", noPort},
		{"listen=:x", noPort},
		{"listen=:70000", noPort},
		{"listen=", noPort},
		{"url=hooks.example.com", noURL},
		{"url=ftp://hooks.example.com", noURL},
		{"url=https://hooks.example.com/path", noURL},
		{"url=https://user:pass@hooks.example.com", noURL},
		{"url=https://hooks.example.com?x", noURL},
		{"url=http://hooks.example.org", plainWay},
		{"url=http://192.168.1.5:8080", plainWay},
		{"admin-listen=x", noPort},
		{"admin-url=https://admin.example.com", "only works together with --admin-listen"},
		{"max-body=101M", outside},
		{"max-body=0", outside},
		{"max-body=9999999999999T", outside},
		{"max-body=5X", noSize},
		{"max-body=M", noSize},
		{"max-storage=-1", outside},
		{"min-free=", noSize},
		{"keep=30", noTime},
		{"keep=xd", noTime},
		{"keep=0d", outside},
		{"keep=1s", outside},
		{"rate=0", outside},
		{"rate=x", outside},
		{"insecure-http=maybe", "needs true or false"},
	} {
		option, _, _ := strings.Cut(test.change, "=")

		_, err := parse(test.change)
		if err == nil || !strings.Contains(err.Error(), ": --"+option+" ") || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: %v, want %q", test.change, err, test.want)
		}
	}
}

func TestPlainHTTPHasToBeAskedFor(t *testing.T) {
	t.Parallel()

	for _, changes := range [][]string{
		{"url=http://localhost:80"},
		{"url=http://[::1]:80"},
		{"url=http://hooks.example.com", "insecure-http=true"},
		{"url=http://hooks.example.com", "admin-listen=127.0.0.1:81"},
		{"admin-listen=:81", "admin-url=http://admin.example.com", "insecure-http=1"},
	} {
		_, err := parse(changes...)
		assert.Is(t, strings.Join(changes, " "), err, nil)
	}

	_, err := parse("admin-listen=:81", "admin-url=http://admin.example.com")
	assert.True(t, "the pages are refused over plain HTTP", err != nil && strings.Contains(err.Error(), "--admin-url"))
}
