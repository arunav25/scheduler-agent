package googleauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/arunav25/scheduler-agent/internal/calendar"
)

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuf) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

// googleFiles writes a Desktop client file that points at tokenURL.
func googleFiles(t *testing.T, tokenURL string) (creds, token string) {
	t.Helper()
	dir := t.TempDir()
	creds, token = filepath.Join(dir, "credentials.json"), filepath.Join(dir, "token.json")
	b, _ := json.Marshal(map[string]any{"installed": map[string]any{
		"client_id": "id", "client_secret": "client-secret", "auth_uri": "http://auth.invalid/auth",
		"token_uri": tokenURL, "redirect_uris": []string{"http://localhost"}}})
	if err := os.WriteFile(creds, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return creds, token
}

func TestLogin(t *testing.T) {
	var verifier atomic.Value
	scope := strings.Join(Scopes, " ")
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		verifier.Store(r.Form.Get("code_verifier"))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at-secret", "refresh_token": "rt-secret", "expires_in": 3600, "token_type": "Bearer", "scope": scope})
	}))
	defer ts.Close()

	tests := []struct {
		name    string
		state   func(real string) string // the state the browser sends back
		scope   string
		wantErr string
	}{
		{"signs in", func(s string) string { return s }, scope, ""},
		{"state mismatch", func(string) string { return "forged" }, scope, "wrong state"},
		{"a permission unticked", func(s string) string { return s }, Scopes[0], "events.freebusy"},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			scope = c.scope
			creds, token := googleFiles(t, ts.URL)
			out := &lockedBuf{}
			done := make(chan error, 1)
			go func() {
				done <- Login(context.Background(), Config{CredentialsFile: creds, TokenFile: token, Timeout: 5 * time.Second}, out)
			}()
			var u *url.URL
			for i := 0; u == nil && i < 200; i++ {
				if m := regexp.MustCompile(`http://auth\.invalid\S+`).FindString(out.String()); m != "" {
					u, _ = url.Parse(m)
				}
				time.Sleep(10 * time.Millisecond)
			}
			if u == nil {
				t.Fatal("no auth URL printed")
			}
			q := u.Query()
			if q.Get("code_challenge") == "" || q.Get("code_challenge_method") != "S256" || q.Get("state") == "" || q.Get("access_type") != "offline" {
				t.Fatalf("auth URL lacks PKCE, state or offline access: %v", q)
			}
			redirect := q.Get("redirect_uri") + "?code=the-code&state=" + url.QueryEscape(c.state(q.Get("state")))
			resp, err := http.Get(redirect)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			err = <-done
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err = %v, want %q", err, c.wantErr)
				}
				if _, serr := os.Stat(token); serr == nil {
					t.Error("a token was saved after a failed sign-in")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			h := sha256.Sum256([]byte(verifier.Load().(string)))
			if base64.RawURLEncoding.EncodeToString(h[:]) != q.Get("code_challenge") {
				t.Error("the code verifier does not match the challenge")
			}
			if fi, err := os.Stat(token); err != nil || fi.Mode().Perm() != 0o600 {
				t.Errorf("token file: %v, %v", fi, err)
			}
			if strings.Contains(out.String(), "the-code") || strings.Contains(out.String(), "at-secret") {
				t.Error("output holds the code or a token")
			}
		})
	}
}

func TestRefreshedTokenIsSavedAndRefusalSaysSignIn(t *testing.T) {
	refused := false
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if refused {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":"invalid_grant","error_description":"Token has been revoked for alice@example.com"}`)
			return
		}
		fmt.Fprint(w, `{"access_token":"new-access","token_type":"Bearer","expires_in":3600}`)
	}))
	defer ts.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"e1","status":"confirmed","start":{"dateTime":"2026-06-11T10:00:00Z"},"end":{"dateTime":"2026-06-11T11:00:00Z"}}`)
	}))
	defer api.Close()

	creds, tokenFile := googleFiles(t, ts.URL)
	expired := &oauth2.Token{AccessToken: "old", RefreshToken: "refresh", Expiry: time.Now().Add(-time.Hour)}
	if err := saveToken(tokenFile, expired); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tokenFile, 0o644); err != nil { // others can read: it must be fixed on load
		t.Fatal(err)
	}
	g := calendar.NewGoogle(calendar.GoogleConfig{}, nil, NewTokenFunc(creds, tokenFile, nil), optionEndpoint(api.URL))
	if _, err := g.GetEvent(context.Background(), "e1"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(tokenFile)
	fi, _ := os.Stat(tokenFile)
	if !strings.Contains(string(b), "new-access") || !strings.Contains(string(b), "refresh") || fi.Mode().Perm() != 0o600 {
		t.Errorf("saved token %s, mode %v", b, fi.Mode().Perm())
	}

	// Google refuses the next refresh: the answer is "sign in", with no Google text.
	refused = true
	if err := saveToken(tokenFile, expired); err != nil {
		t.Fatal(err)
	}
	g = calendar.NewGoogle(calendar.GoogleConfig{}, nil, NewTokenFunc(creds, tokenFile, nil), optionEndpoint(api.URL))
	_, err := g.GetEvent(context.Background(), "e1")
	if !errors.Is(err, calendar.ErrNotSignedIn) || strings.Contains(err.Error(), "alice") || strings.Contains(err.Error(), "revoked") {
		t.Errorf("refused refresh: %v", err)
	}
}
