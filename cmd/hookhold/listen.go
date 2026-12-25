package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/umpty/hookhold/internal/link"
)

const (
	tokenVariable    = "HOOKHOLD_TOKEN"
	serverVariable   = "HOOKHOLD_SERVER"
	insecureVariable = "HOOKHOLD_INSECURE_HTTP"
	secretLimit      = 4096
)

var (
	errAddress  = errors.New("needs an address such as http://localhost:3000/webhooks")
	errServer   = errors.New("needs the address of the server, as in --server https://hooks.example.com or HOOKHOLD_SERVER")
	errPlain    = errors.New("would send the token over plain HTTP. Use https, or set HOOKHOLD_INSECURE_HTTP=true to accept that")
	errNoToken  = errors.New("needs a token, in HOOKHOLD_TOKEN, in the file of --token-file or typed at the prompt. The page of the target makes one")
	errPassword = errors.New("needs a password on the standard input or typed at the prompt")
)

type listenOptions struct {
	server      string
	tokenFile   string
	appendPath  bool
	skipWaiting bool
	json        bool
	quiet       bool
}

func listenCommand() *cobra.Command {
	options := &listenOptions{}
	command := &cobra.Command{
		Use:   "listen <address>",
		Short: "Get webhooks from a server and pass them on to a program on this machine",
		Long: `Get webhooks from a server and pass them on to a program on this machine.

The server needs a target that connects by itself. Its page makes the token.
What came in while nothing was connected is passed on first, in the order of arrival.

  HOOKHOLD_SERVER   --server
  HOOKHOLD_TOKEN    the token, there is no option for it because others could see it

With --json every webhook is one line with time, id, method, path, attempt, status, error and duration_ms.
Without an answer of the program status is 0.`,
		Example: "  hookhold listen --server https://hooks.example.com http://localhost:3000/webhooks",
		Args:    usage(cobra.ExactArgs(1)),
		RunE: func(command *cobra.Command, arguments []string) error {
			return listen(command, options, arguments[0])
		},
	}
	flags := command.Flags()
	flags.StringVar(&options.server, "server", "", "address of the server")
	flags.StringVar(&options.tokenFile, "token-file", "", "file with the token")
	flags.BoolVar(&options.appendPath, "append-path", false, "add the path below the address of the inbox")
	flags.BoolVar(&options.skipWaiting, "skip-waiting", false, "leave out what came in before the start")
	flags.BoolVar(&options.json, "json", false, "print one JSON object per webhook")
	flags.BoolVar(&options.quiet, "quiet", false, "print nothing but errors")

	return command
}

func listen(command *cobra.Command, options *listenOptions, address string) error {
	target, err := webAddress(address)
	if err != nil {
		return usageError{fmt.Errorf("%q %w", address, errAddress)}
	}

	from, err := serverAddress(options.server)
	if err != nil {
		return usageError{err}
	}

	token, err := readToken(options.tokenFile)
	if err != nil {
		return err
	}

	output := &eventPrinter{options: options, out: command.OutOrStdout(), notes: command.ErrOrStderr()}
	output.note("waiting for webhooks from " + from.String())

	client := &link.Client{
		Server: from, Token: token, Target: target, PassPath: options.appendPath, SkipWaiting: options.skipWaiting,
		Done: output.event, Note: output.trouble,
	}

	return errors.Join(client.Run(command.Context()), output.err)
}

func serverAddress(text string) (*url.URL, error) {
	if text == "" {
		text = os.Getenv(serverVariable)
	}

	address, err := webAddress(text)
	if err != nil || strings.Trim(address.Path, "/") != "" || address.RawQuery != "" {
		return nil, errServer
	}

	insecure, err := strconv.ParseBool(os.Getenv(insecureVariable))
	if address.Scheme == "http" && !isLoopback(address.Hostname()) && (err != nil || !insecure) {
		return nil, fmt.Errorf("%s %w", address, errPlain)
	}

	return address, nil
}

func webAddress(text string) (*url.URL, error) {
	address, err := url.Parse(text)
	if err != nil || address.Scheme != "http" && address.Scheme != "https" || address.Hostname() == "" {
		return nil, errAddress
	}

	return address, nil
}

func isLoopback(host string) bool {
	address := net.ParseIP(host)

	return strings.EqualFold(host, "localhost") || address != nil && address.IsLoopback()
}

func readToken(path string) (string, error) {
	if path != "" {
		file, err := os.Open(path) //nolint:gosec // the user names it
		if err != nil {
			return "", fmt.Errorf("token: %w", err)
		}

		text, err := io.ReadAll(io.LimitReader(file, secretLimit))
		if err = errors.Join(err, file.Close()); err != nil {
			return "", fmt.Errorf("token: %w", err)
		}

		return strings.TrimSpace(string(text)), nil
	}

	if token := os.Getenv(tokenVariable); token != "" {
		return strings.TrimSpace(token), nil
	}

	token, err := ask("Token: ", errNoToken)

	return strings.TrimSpace(token), err
}

// ask reads something secret from the terminal without showing it.
func ask(prompt string, missing error) (string, error) {
	input := int(os.Stdin.Fd())
	if !term.IsTerminal(input) {
		return "", usageError{missing}
	}

	if _, err := os.Stderr.WriteString(prompt); err != nil {
		return "", fmt.Errorf("prompt: %w", err)
	}

	text, err := term.ReadPassword(input)
	if _, printed := os.Stderr.WriteString("\n"); err != nil || printed != nil {
		return "", fmt.Errorf("prompt: %w", errors.Join(err, printed))
	}

	return string(text), nil
}

type eventPrinter struct {
	options *listenOptions
	out     io.Writer
	notes   io.Writer
	err     error
}

func (p *eventPrinter) event(event *link.Event) {
	if p.err != nil {
		return
	}

	switch {
	case p.options.json:
		p.err = json.NewEncoder(p.out).Encode(event)
	case p.options.quiet:
	default:
		_, p.err = io.WriteString(p.out, line(event))
	}
}

// line shows a webhook to a person. The path is from a stranger, and its query may hold secrets.
func line(event *link.Event) string {
	path, query, found := strings.Cut(event.Path, "?")
	if found && query != "" {
		path += "?..."
	}

	if path == "" {
		path = "/"
	}

	path = strings.Trim(strconv.QuoteToASCII(path), `"`)

	result := event.Error
	if event.Status != 0 {
		result = strings.TrimSpace(strconv.Itoa(event.Status) + " " + event.Error)
	}

	return fmt.Sprintf("%s %s %s %s, %d ms, attempt %d, %s\n", event.Time.Local().Format("15:04:05"), strings.Trim(strconv.QuoteToASCII(event.Method), `"`),
		path, strings.Trim(strconv.Quote(result), `"`), event.Duration, event.Attempt, event.UID)
}

func (p *eventPrinter) note(text string) {
	if !p.options.quiet {
		p.trouble(text)
	}
}

func (p *eventPrinter) trouble(text string) {
	if _, err := io.WriteString(p.notes, "hookhold: "+text+"\n"); err != nil && p.err == nil {
		p.err = err
	}
}
