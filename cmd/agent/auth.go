package main

import (
	"context"
	"errors"
	"flag"
	"io"

	"github.com/arunav25/scheduler-agent/internal/calendar/googleauth"
)

// runAuth handles "agent auth google": the one-time Google sign-in. It needs
// no server. The files come from GOOGLE_CREDENTIALS_FILE and GOOGLE_TOKEN_FILE.
func runAuth(ctx context.Context, args []string, getenv func(string) string, out io.Writer) error {
	if len(args) == 0 || args[0] != "google" {
		return errors.New("usage: agent auth google [-listen host:port]")
	}
	fs := flag.NewFlagSet("auth google", flag.ContinueOnError)
	fs.SetOutput(out)
	listen := fs.String("listen", "127.0.0.1:0", "address for the redirect; a random port by default")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	creds, token := getenv("GOOGLE_CREDENTIALS_FILE"), getenv("GOOGLE_TOKEN_FILE")
	if creds == "" {
		creds = "google/credentials.json"
	}
	if token == "" {
		token = "google/token.json"
	}
	return googleauth.Login(ctx, googleauth.Config{CredentialsFile: creds, TokenFile: token, Listen: *listen}, out)
}
