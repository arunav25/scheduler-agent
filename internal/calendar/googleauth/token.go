package googleauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"github.com/arunav25/scheduler-agent/internal/calendar"
)

// saveToken writes the token to path with mode 0600. It writes a new file in
// the same directory and renames it, so a reader never sees half a token.
func saveToken(path string, t *oauth2.Token) error {
	b, err := json.Marshal(t)
	if err != nil {
		return errors.New("googleauth: cannot encode token")
	}
	tmp := fmt.Sprintf("%s.%d.tmp", path, time.Now().UnixNano())
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return errors.New("googleauth: cannot write the token file")
	}
	_, werr := f.Write(b)
	serr := f.Sync()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		_ = os.Remove(tmp)
		return errors.New("googleauth: cannot write the token file")
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return errors.New("googleauth: cannot replace the token file")
	}
	return nil
}

// loadToken reads the token file. A file that others can read is chmod to
// 0600; if that fails the token is unusable. Any problem means: not signed in.
func loadToken(path string) (*oauth2.Token, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, calendar.ErrNotSignedIn
	}
	if fi.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(path, 0o600); err != nil {
			return nil, calendar.ErrNotSignedIn
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, calendar.ErrNotSignedIn
	}
	var t oauth2.Token
	if json.Unmarshal(b, &t) != nil || (t.RefreshToken == "" && t.AccessToken == "") {
		return nil, calendar.ErrNotSignedIn
	}
	return &t, nil
}

// persistSource saves every refreshed token. One mutex guards the refresh
// and the save.
type persistSource struct {
	mu   sync.Mutex
	base oauth2.TokenSource
	path string
	last string // access token last saved
	log  *slog.Logger
}

func (p *persistSource) Token() (*oauth2.Token, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, err := p.base.Token()
	if err != nil {
		return nil, err
	}
	if t.AccessToken != p.last {
		// A failed save keeps the token in memory. The log has no detail.
		if err := saveToken(p.path, t); err != nil {
			p.log.Warn("google token not saved")
		}
		p.last = t.AccessToken
	}
	return t, nil
}

// NewTokenFunc returns a calendar.TokenFunc. It reads the files when it is
// called, never earlier, so a server starts without a token. log may be nil.
func NewTokenFunc(credFile, tokenFile string, log *slog.Logger) calendar.TokenFunc {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return func(context.Context) (*http.Client, error) {
		cfg, err := readCredentials(credFile)
		if err != nil {
			return nil, calendar.ErrNotSignedIn
		}
		tok, err := loadToken(tokenFile)
		if err != nil {
			return nil, err
		}
		// The client outlives the call that made it: use its own context.
		ctx := context.WithValue(context.Background(), oauth2.HTTPClient, &http.Client{Timeout: 30 * time.Second})
		src := &persistSource{base: cfg.TokenSource(ctx, tok), path: tokenFile, last: tok.AccessToken, log: log}
		return oauth2.NewClient(ctx, src), nil
	}
}
