package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/bhaskell/Concordia/internal/auth"
	"github.com/bhaskell/Concordia/internal/config"
	"github.com/bhaskell/Concordia/internal/provider"
)

// icloudCheckTimeout bounds checking a new password against iCloud.
const icloudCheckTimeout = 2 * time.Minute

// passwordReader prompts for and reads a secret without echoing it.
type passwordReader func(prompt string) (string, error)

// readPasswordFromTerminal reads from the controlling terminal with echo off.
// It refuses anything else: a password piped in or typed into a session with
// no terminal would be echoed or end up in shell history.
func readPasswordFromTerminal(prompt string) (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return "", errors.New("the password prompt needs a terminal; over ssh, run it with ssh -t")
	}
	fmt.Fprint(authOut, prompt)
	b, err := term.ReadPassword(fd)
	fmt.Fprintln(authOut)
	if err != nil {
		return "", fmt.Errorf("reading the password: %w", err)
	}
	return string(b), nil
}

// authICloud asks for an iCloud account's app-specific password, checks it
// against iCloud by listing the account's calendars, and only then saves it.
func authICloud(ctx context.Context, cfg *config.Config, acct config.Account, read passwordReader, log *slog.Logger) error {
	username := strings.TrimSpace(acct.Email)
	fmt.Fprintf(authOut, "Signing in %s to iCloud.\n"+
		"Use an app-specific password, not the Apple Account password. Create one at\n"+
		"account.apple.com under Sign-In and Security, App-Specific Passwords.\n", acct.Label())
	pw, err := read("App-specific password (not shown): ")
	if err != nil {
		return err
	}
	pw = strings.TrimSpace(pw)
	if pw == "" {
		return errors.New("no password entered; nothing was saved")
	}
	cred := auth.AppPassword{Username: username, Password: pw}

	prov, err := icloudProvider(cfg, cred)
	if err != nil {
		return err
	}
	checkCtx, cancel := context.WithTimeout(ctx, icloudCheckTimeout)
	defer cancel()
	if _, err := prov.AccountEmail(checkCtx); err != nil {
		if errors.Is(err, provider.ErrUnauthorized) {
			return fmt.Errorf("iCloud rejected the sign-in for %s: check the email and use an app-specific password (nothing was saved)", acct.Label())
		}
		return fmt.Errorf("reaching iCloud: %w (nothing was saved)", err)
	}
	cals, err := prov.Calendars(checkCtx)
	if err != nil {
		return fmt.Errorf("listing calendars: %w (nothing was saved)", err)
	}

	tokStore, err := authFileTokenStore(cfg)
	if err != nil {
		return err
	}
	if err := tokStore.SavePassword(acct.Ref(), cred); err != nil {
		return err
	}
	return recordAuthorized(ctx, cfg, acct, cals, log)
}
