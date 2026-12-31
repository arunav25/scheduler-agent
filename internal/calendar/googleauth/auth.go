// Package googleauth signs the user in to Google with the desktop-app flow
// (loopback redirect, state and PKCE) and keeps the token in a file.
package googleauth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

// Scopes are the smallest that allow events and free/busy. The first covers
// every event on calendars the user owns. The second reads availability.
var Scopes = []string{
	"https://www.googleapis.com/auth/calendar.events.owned",
	"https://www.googleapis.com/auth/calendar.events.freebusy",
}

// Config says where the files are and where the sign-in listens.
type Config struct {
	CredentialsFile string
	TokenFile       string
	Listen          string        // default 127.0.0.1:0, a random port
	Timeout         time.Duration // wait for the browser; default 5 minutes
}

// readCredentials parses a Desktop client file.
func readCredentials(path string) (*oauth2.Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("cannot read the credentials file")
	}
	cfg, err := configFromJSON(b)
	if err != nil {
		return nil, errors.New("the credentials file is not a Google Desktop client")
	}
	return cfg, nil
}

type callback struct {
	code string
	err  error
}

// Login runs the sign-in. It prints the URL to open, waits for one callback,
// checks the state, exchanges the code with the PKCE verifier and saves the
// token. It never prints the code or the token.
func Login(ctx context.Context, c Config, out io.Writer) error {
	cfg, err := readCredentials(c.CredentialsFile)
	if err != nil {
		return fmt.Errorf("%w: download the OAuth client (Desktop app) from Google Cloud and save it as %s", err, c.CredentialsFile)
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:0"
	}
	if c.Timeout == 0 {
		c.Timeout = 5 * time.Minute
	}
	ln, err := net.Listen("tcp", c.Listen)
	if err != nil {
		return errors.New("cannot listen for the Google redirect")
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	cfg.RedirectURL = fmt.Sprintf("http://127.0.0.1:%d/callback", port)

	state, err := randomString()
	if err != nil {
		return errors.New("cannot make a random state")
	}
	verifier := oauth2.GenerateVerifier()

	got := make(chan callback, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /callback", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		var cb callback
		switch {
		case subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1:
			cb.err = errors.New("the redirect had the wrong state: sign-in stopped")
		case q.Get("error") != "":
			cb.err = errors.New("Google refused the sign-in")
		case q.Get("code") == "":
			cb.err = errors.New("the redirect had no code")
		default:
			cb.code = q.Get("code")
		}
		// The answer is written first: Login closes the server after it
		// has the result, and must not cut the reply to the browser.
		defer func() {
			select {
			case got <- cb:
			default: // only the first callback counts
			}
		}()
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if cb.err != nil {
			http.Error(w, "Sign-in failed. Return to the terminal.", http.StatusBadRequest)
			return
		}
		fmt.Fprintln(w, "Received. Return to the terminal to see the result.")
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()

	// prompt=consent: a second sign-in then still returns a refresh token.
	url := cfg.AuthCodeURL(state, oauth2.AccessTypeOffline, oauth2.S256ChallengeOption(verifier),
		oauth2.SetAuthURLParam("prompt", "consent"))
	fmt.Fprintf(out, "Open this URL in a browser and allow access:\n\n%s\n\nWaiting for the redirect to http://127.0.0.1:%d/callback ...\n", url, port)

	var cb callback
	select {
	case cb = <-got:
	case <-time.After(c.Timeout):
		return errors.New("timed out waiting for the sign-in")
	case <-ctx.Done():
		return errors.New("sign-in cancelled")
	}
	if cb.err != nil {
		return cb.err
	}
	ectx := context.WithValue(ctx, oauth2.HTTPClient, &http.Client{Timeout: 30 * time.Second})
	tok, err := cfg.Exchange(ectx, cb.code, oauth2.VerifierOption(verifier))
	if err != nil {
		return errors.New("Google did not accept the sign-in code")
	}
	if err := checkGrant(tok); err != nil {
		return err
	}
	if err := saveToken(c.TokenFile, tok); err != nil {
		return err
	}
	fmt.Fprintln(out, "Signed in. The token is saved.")
	return nil
}

// checkGrant refuses a token that lacks a refresh token or a permission. The
// user can untick permissions on the consent screen.
func checkGrant(t *oauth2.Token) error {
	granted, _ := t.Extra("scope").(string)
	have := strings.Fields(granted)
	for _, s := range Scopes {
		found := false
		for _, h := range have {
			found = found || h == s
		}
		if !found {
			return fmt.Errorf("a permission was not allowed: %s. Sign in again and tick every permission", s[strings.LastIndex(s, "/")+1:])
		}
	}
	if t.RefreshToken == "" {
		return errors.New("Google gave no refresh token. Remove this app at https://myaccount.google.com/permissions and sign in again")
	}
	return nil
}

func randomString() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
