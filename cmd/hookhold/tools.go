package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/umpty/hookhold/internal/server"
	"github.com/umpty/hookhold/internal/store"
	"github.com/umpty/hookhold/internal/web"
)

const healthTime = 5 * time.Second

var (
	errDifferent = errors.New("the two passwords are not the same")
	errNoData    = errors.New("there is no data in this directory, name another one with --data or HOOKHOLD_DATA")
	errTerminal  = errors.New("a backup is not text, send it to a file as in: hookhold backup - > hookhold.db")
	errNotReady  = errors.New("the server is not ready")
)

func settingsNamed(options ...string) []server.Setting {
	var chosen []server.Setting

	for _, setting := range server.SettingList() {
		for _, option := range options {
			if setting.Option == option {
				chosen = append(chosen, setting)
			}
		}
	}

	return chosen
}

// withStore opens the data next to a running server, or alone when none is running.
func withStore(command *cobra.Command, settings []server.Setting, do func(*store.Store) error) error {
	directory, err := server.DataDirectory(settingsOf(command, settings)("data"))
	if err != nil {
		return usageError{err}
	}

	opened, err := store.Open(command.Context(), store.Options{Directory: directory, Beside: true})
	if err != nil {
		return fmt.Errorf("%s: %w", directory, err)
	}

	return errors.Join(do(opened), opened.Close())
}

func passwordCommand() *cobra.Command {
	settings := settingsNamed("data")
	command := &cobra.Command{
		Use:     "password",
		Short:   "Set the password and sign out every browser, also while the server runs",
		Example: "  hookhold password\n  hookhold password < password.txt",
		Args:    usage(cobra.NoArgs),
		RunE: func(command *cobra.Command, _ []string) error {
			directory, err := hasData(settingsOf(command, settings)("data"))
			if err != nil {
				return err
			}

			password, err := readPassword()
			if err != nil {
				return err
			}

			if err := web.CheckPassword(password); err != nil {
				return fmt.Errorf("the password is refused: %w", err)
			}

			return withStore(command, settings, func(opened *store.Store) error {
				if err := opened.SetPassword(command.Context(), web.HashPassword(password)); err != nil {
					return fmt.Errorf("the password is not changed: %w", err)
				}

				_, err := fmt.Fprintf(command.ErrOrStderr(), "hookhold: new password for %s, every browser is signed out\n", directory)

				return err //nolint:wrapcheck // the output says it all
			})
		},
	}
	addSettings(command, settings)

	return command
}

func readPassword() (string, error) {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		text, err := io.ReadAll(io.LimitReader(os.Stdin, secretLimit))
		if err != nil {
			return "", fmt.Errorf("password: %w", err)
		}

		password := strings.TrimRight(string(text), "\r\n")
		if password == "" {
			return "", usageError{errPassword}
		}

		return password, nil
	}

	first, err := ask("New password: ", errPassword)
	if err != nil {
		return "", err
	}

	second, err := ask("Again: ", errPassword)
	if err != nil {
		return "", err
	}

	if first != second {
		return "", errDifferent
	}

	return first, nil
}

func backupCommand() *cobra.Command {
	settings := settingsNamed("data")
	command := &cobra.Command{
		Use:     "backup <file>",
		Short:   "Write a complete copy of the data to a new file, or to the standard output with -, also while the server runs",
		Example: "  hookhold backup /srv/backup/hookhold.db\n  hookhold backup - > hookhold.db",
		Args:    usage(cobra.ExactArgs(1)),
		RunE: func(command *cobra.Command, arguments []string) error {
			directory, err := hasData(settingsOf(command, settings)("data"))
			if err != nil {
				return err
			}

			return withStore(command, settings, func(opened *store.Store) error {
				if arguments[0] == "-" {
					return streamBackup(command.Context(), opened, directory)
				}

				return opened.Backup(command.Context(), arguments[0])
			})
		},
	}
	addSettings(command, settings)

	return command
}

// streamBackup makes the copy next to the data first, because the copy has to be complete before it is of use.
func streamBackup(ctx context.Context, opened *store.Store, directory string) (err error) {
	if term.IsTerminal(int(os.Stdout.Fd())) {
		return usageError{errTerminal}
	}

	path := filepath.Join(directory, "backup-"+strings.ToLower(rand.Text())+".db")
	if err := opened.Backup(ctx, path); err != nil {
		return err //nolint:wrapcheck // it says what it was doing
	}

	defer func() { err = errors.Join(err, os.Remove(path)) }()

	file, err := os.Open(path) //nolint:gosec // the name was made here
	if err != nil {
		return fmt.Errorf("backup: %w", err)
	}

	_, err = io.Copy(os.Stdout, file)
	if err = errors.Join(err, file.Close()); err != nil {
		return fmt.Errorf("backup: %w", err)
	}

	return nil
}

// hasData refuses to make a new database where one is expected. It returns the directory.
func hasData(text string) (string, error) {
	directory, err := server.DataDirectory(text)
	if err != nil {
		return "", usageError{err}
	}

	if _, err := os.Stat(store.File(directory)); err != nil {
		return "", fmt.Errorf("%s: %w", directory, errNoData)
	}

	return directory, nil
}

func healthCommand() *cobra.Command {
	settings := settingsNamed("listen")
	command := &cobra.Command{
		Use:     "health",
		Short:   "Ask the server on this machine whether it can take webhooks",
		Example: "  hookhold health",
		Args:    usage(cobra.NoArgs),
		RunE: func(command *cobra.Command, _ []string) error {
			return health(command.Context(), settingsOf(command, settings)("listen"))
		},
	}
	addSettings(command, settings)

	return command
}

func health(ctx context.Context, listen string) error {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return usageError{fmt.Errorf("--listen %q: %w", listen, err)}
	}

	if address := net.ParseIP(host); host == "" || address != nil && address.IsUnspecified() {
		host = "127.0.0.1"
	}

	ctx, cancel := context.WithTimeout(ctx, healthTime)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(host, port)+"/readyz", http.NoBody)
	if err != nil {
		return fmt.Errorf("health: %w", err)
	}

	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return fmt.Errorf("health: %w", err)
	}

	text, err := io.ReadAll(io.LimitReader(response.Body, secretLimit))
	if err = errors.Join(err, response.Body.Close()); err != nil {
		return fmt.Errorf("health: %w", err)
	}

	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: %s", errNotReady, strings.TrimSpace(string(text)))
	}

	return nil
}
