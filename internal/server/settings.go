package server

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	largestBody  = 100 << 20
	largestRate  = 100000
	day          = 24 * time.Hour
	kibi         = 1 << 10
	longestDays  = 36500
	connections  = 2000
	defaultPort  = "8080"
	loopbackHost = "127.0.0.1"
	plainScheme  = "http"
	secureScheme = "https"
	windows      = "windows"
)

// The reasons to refuse a setting.
var (
	errURL      = errors.New("needs an address such as https://hooks.example.com, without a path")
	errInsecure = errors.New("sends the password over plain HTTP. Use https, or set HOOKHOLD_INSECURE_HTTP=true to accept that")
	errSize     = errors.New("needs a size such as 500K, 25M or 10G")
	errDuration = errors.New("needs a time such as 12h or 30d")
	errRange    = errors.New("is out of range")
	errListen   = errors.New("needs a host and a port, such as 127.0.0.1:8080 or :8080")
	errBool     = errors.New("needs true or false")
	errAlone    = errors.New("only works together with --admin-listen")
	errNoHome   = errors.New("no directory for data is known, set HOOKHOLD_DATA")
)

// Setting is one thing that can be configured, as an option or in the environment.
type Setting struct {
	Option   string
	Variable string
	Default  string
	Help     string
}

// SettingList lists the settings of the server.
func SettingList() []Setting {
	return []Setting{
		{"listen", "HOOKHOLD_LISTEN", loopbackHost + ":" + defaultPort, "address and port to listen on"},
		{"url", "HOOKHOLD_URL", "", "public address, such as https://hooks.example.com (default http://127.0.0.1 with the port)"},
		{"admin-listen", "HOOKHOLD_ADMIN_LISTEN", "", "serve the pages here, and only webhooks on the other address"},
		{"admin-url", "HOOKHOLD_ADMIN_URL", "", "address of the pages, when they have their own"},
		{"data", "HOOKHOLD_DATA", "", "directory of the data (default " + dataHelp() + ")"},
		{"max-body", "HOOKHOLD_MAX_BODY", "25M", "largest body of a webhook, up to 100M"},
		{"rate", "HOOKHOLD_RATE", "50", "webhooks per second that an inbox takes in the long run, ten times as many at once"},
		{"keep", "HOOKHOLD_KEEP", "30d", "how long webhooks are kept"},
		{"max-storage", "HOOKHOLD_MAX_STORAGE", "10G", "refuse webhooks when the data is this large, 0 for no limit"},
		{"min-free", "HOOKHOLD_MIN_FREE", "256M", "refuse webhooks when the disk has less free than this"},
		{"insecure-http", "HOOKHOLD_INSECURE_HTTP", "false", "allow a public address without https"},
	}
}

func dataHelp() string {
	if runtime.GOOS == windows {
		return `%LOCALAPPDATA%\hookhold`
	}

	if runtime.GOOS == "darwin" {
		return "~/Library/Application Support/hookhold"
	}

	return "~/.local/share/hookhold"
}

// Settings are the checked settings of the server.
type Settings struct {
	Listen      string
	AdminListen string
	Public      *url.URL
	Admin       *url.URL
	Data        string
	MaxBody     int64
	Rate        int
	Keep        time.Duration
	MaxStorage  int64
	MinFree     int64
	// CleanEvery is the time between two looks for webhooks that are too old. It is no option.
	CleanEvery time.Duration
	// Connections is how many a listener has open at once. It is no option.
	Connections int
}

// Parse checks the settings. The function gives the text of a setting by the name of its option.
func Parse(text func(option string) string) (*Settings, error) {
	settings := &Settings{Listen: text("listen"), AdminListen: text("admin-listen"), CleanEvery: time.Minute, Connections: connections}

	var insecure bool

	checks := []struct {
		option string
		check  func(text string) error
	}{
		{"listen", checkListen},
		{"admin-listen", checkOptionalListen},
		{"max-body", into(&settings.MaxBody, sizeWithin(1, largestBody))},
		{"max-storage", into(&settings.MaxStorage, sizeWithin(0, math.MaxInt64))},
		{"min-free", into(&settings.MinFree, sizeWithin(0, math.MaxInt64))},
		{"keep", into(&settings.Keep, parseDuration)},
		{"rate", into(&settings.Rate, parseRate)},
		{"data", into(&settings.Data, DataDirectory)},
		{"insecure-http", into(&insecure, parseBool)},
		{"url", func(text string) error { return settings.setPublic(text, insecure) }},
		{"admin-url", func(text string) error { return settings.setAdmin(text, insecure) }},
	}

	var problems []error

	for _, one := range checks {
		if err := one.check(text(one.option)); err != nil {
			problems = append(problems, fmt.Errorf("--%s %q %w", one.option, text(one.option), err))
		}
	}

	return settings, errors.Join(problems...)
}

func into[T any](target *T, parse func(string) (T, error)) func(string) error {
	return func(text string) error {
		value, err := parse(text)
		*target = value

		return err
	}
}

func (s *Settings) setPublic(text string, insecure bool) error { //nolint:revive // it is a setting too
	address, err := parseURL(text, s.Listen)
	if err != nil {
		return err
	}

	s.Public, s.Admin = address, address

	if s.AdminListen != "" || insecure {
		return nil
	}

	return checkPrivate(address)
}

func (s *Settings) setAdmin(text string, insecure bool) error { //nolint:revive // it is a setting too
	if s.AdminListen == "" {
		if text != "" {
			return errAlone
		}

		return nil
	}

	address, err := parseURL(text, s.AdminListen)
	if err != nil {
		return err
	}

	s.Admin = address

	if insecure {
		return nil
	}

	return checkPrivate(address)
}

// checkPrivate refuses an address where the password can be read on its way.
func checkPrivate(address *url.URL) error {
	if address.Scheme == plainScheme && !loopback(address.Hostname()) {
		return errInsecure
	}

	return nil
}

func parseBool(text string) (bool, error) {
	value, err := strconv.ParseBool(text)
	if err != nil {
		return false, errBool
	}

	return value, nil
}

func parseRate(text string) (int, error) {
	number, err := strconv.Atoi(text)
	if err != nil || number < 1 || number > largestRate {
		return 0, errRange
	}

	return number, nil
}

// DataDirectory returns the directory of the data, or the usual place on this system when the text is empty.
func DataDirectory(text string) (string, error) {
	if text != "" {
		return text, nil
	}

	if directory := os.Getenv("XDG_DATA_HOME"); directory != "" && runtime.GOOS != windows {
		return filepath.Join(directory, "hookhold"), nil
	}

	if directory := os.Getenv("LOCALAPPDATA"); directory != "" && runtime.GOOS == windows {
		return filepath.Join(directory, "hookhold"), nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", errNoHome
	}

	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "hookhold"), nil
	}

	return filepath.Join(home, ".local", "share", "hookhold"), nil
}

func checkListen(address string) error {
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return errListen
	}

	if number, err := strconv.ParseUint(port, 10, 16); err != nil || number == 0 && port != "0" {
		return errListen
	}

	return nil
}

func checkOptionalListen(address string) error {
	if address == "" {
		return nil
	}

	return checkListen(address)
}

func parseURL(text, listen string) (*url.URL, error) {
	if text == "" {
		_, port, err := net.SplitHostPort(listen)
		if err != nil {
			port = defaultPort
		}

		return &url.URL{Scheme: plainScheme, Host: net.JoinHostPort(loopbackHost, port)}, nil
	}

	parsed, err := url.Parse(strings.TrimSuffix(text, "/"))
	if err != nil || parsed.Hostname() == "" || parsed.Scheme != plainScheme && parsed.Scheme != secureScheme {
		return nil, errURL
	}

	plain := &url.URL{Scheme: parsed.Scheme, Host: parsed.Host}
	if plain.String() != parsed.String() {
		return nil, errURL
	}

	return plain, nil
}

func loopback(host string) bool {
	address := net.ParseIP(host)

	return strings.EqualFold(host, "localhost") || address != nil && address.IsLoopback()
}

func sizeWithin(smallest, largest int64) func(string) (int64, error) {
	return func(text string) (int64, error) { return parseSize(text, smallest, largest) }
}

func parseSize(text string, smallest, largest int64) (int64, error) {
	units := map[string]int64{"": 1, "K": kibi, "M": kibi * kibi, "G": kibi * kibi * kibi, "T": kibi * kibi * kibi * kibi}

	digits := strings.TrimRight(text, "KMGTkmgt")

	unit, found := units[strings.ToUpper(text[len(digits):])]
	if !found {
		return 0, errSize
	}

	number, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		return 0, errSize
	}

	if number < 0 || number > largest/unit || number*unit < smallest {
		return 0, errRange
	}

	return number * unit, nil
}

func parseDuration(text string) (time.Duration, error) {
	if number, found := strings.CutSuffix(text, "d"); found {
		days, err := strconv.Atoi(number)
		if err != nil {
			return 0, errDuration
		}

		if days < 1 || days > longestDays {
			return 0, errRange
		}

		return time.Duration(days) * day, nil
	}

	duration, err := time.ParseDuration(text)
	if err != nil {
		return 0, errDuration
	}

	if duration < time.Minute || duration > longestDays*day {
		return 0, errRange
	}

	return duration, nil
}
