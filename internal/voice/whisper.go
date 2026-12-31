package voice

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"time"
)

const (
	maxSeconds = 120
	callLimit  = 120 * time.Second
)

// Whisper talks to a whisper.cpp server over HTTP.
type Whisper struct {
	url string
	hc  *http.Client
}

// NewWhisper returns an adapter for the server at baseURL.
func NewWhisper(baseURL string) *Whisper {
	return &Whisper{url: strings.TrimRight(baseURL, "/"), hc: &http.Client{
		Timeout:       callLimit + 5*time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Transcribe sends audio to POST /inference. The file name is fixed, because
// the server logs it. It asks for the words as spoken, with no translation.
func (w *Whisper) Transcribe(ctx context.Context, audio []byte) (Result, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "audio")
	if err != nil {
		return Result{}, ErrUnavailable
	}
	_, _ = fw.Write(audio)
	for _, f := range [][2]string{{"response_format", "verbose_json"}, {"language", "auto"}, {"temperature", "0"},
		{"no_language_probabilities", "true"}, {"duration", fmt.Sprint((maxSeconds + 1) * 1000)}} {
		_ = mw.WriteField(f[0], f[1])
	}
	if mw.Close() != nil {
		return Result{}, ErrUnavailable
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.url+"/inference", &body)
	if err != nil {
		return Result{}, ErrUnavailable
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := w.hc.Do(req)
	if err != nil {
		if parent.Err() != nil {
			return Result{}, parent.Err() // the caller left
		}
		return Result{}, ErrUnavailable
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusInternalServerError:
		var e struct{ Error string }
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&e)
		if e.Error == "FFmpeg conversion failed." {
			return Result{}, ErrUnreadable
		}
		return Result{}, ErrUnavailable
	case resp.StatusCode != http.StatusOK:
		return Result{}, ErrUnavailable
	}
	var r Result
	if json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&r) != nil {
		return Result{}, ErrUnavailable
	}
	if r.Duration > maxSeconds {
		return Result{}, ErrTooLong
	}
	// The server breaks lines in the middle of words: join without a space.
	r.Text = strings.TrimSpace(strings.NewReplacer("\r", "", "\n", "").Replace(r.Text))
	if r.Text == "" {
		return Result{}, ErrNoSpeech
	}
	return r, nil
}
