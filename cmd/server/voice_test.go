package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/arunav25/scheduler-agent/internal/voice"
)

const wavHead = "RIFF\x00\x00\x00\x00WAVEfmt "

// upload posts one file part. An empty auth sends no token.
func (a *testApp) upload(path, auth string, audio []byte) (int, string, http.Header) {
	a.t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "note.wav")
	fw.Write(audio)
	mw.Close()
	req, _ := http.NewRequest("POST", a.ts.URL+path, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var e struct{ Error struct{ Code string } }
	_ = json.Unmarshal(b, &e)
	return resp.StatusCode, e.Error.Code, resp.Header
}

func TestTranscriptions(t *testing.T) {
	a := startApp(t, newDB(t), nil, nil)
	th := a.thread()
	good := "Bearer " + token
	// With voice off the endpoint says 503 and typed messages still work.
	if code, ec, _ := a.upload("/transcriptions", good, []byte(wavHead)); code != 503 || ec != "voice_unavailable" {
		t.Fatalf("voice off: %d %s", code, ec)
	}
	if code, _ := a.post(th, "list tomorrow"); code != 202 {
		t.Fatalf("typed message with voice off: %d", code)
	}
	a.s.mgr.Shutdown(context.Background()) // let the run finish before counting its messages
	before := len(a.view(th).Messages)

	fake := voice.Fake{Res: voice.Result{Text: "book lunch", Language: "english", Duration: 2}}
	a.s.voice = fake
	big := append([]byte(wavHead), make([]byte, 11<<20)...)
	for _, c := range []struct {
		name, path, auth string
		audio            []byte
		err              error
		want             int
		code             string
	}{
		{"ok", "/transcriptions", good, []byte(wavHead), nil, 200, ""},
		{"too large", "/transcriptions", good, big, nil, 413, "audio_too_large"},
		{"unsupported", "/transcriptions", good, []byte("#EXTM3U\n/etc/passwd"), nil, 415, "unsupported_audio"},
	} {
		a.s.voice = voice.Fake{Res: fake.Res, Err: c.err}
		if code, ec, _ := a.upload(c.path, c.auth, c.audio); code != c.want || ec != c.code {
			t.Errorf("%s: got %d %q, want %d %q", c.name, code, ec, c.want, c.code)
		}
	}
	// Transcribing alone adds nothing to the thread, and the log holds no text.
	if n := len(a.view(th).Messages); n != before {
		t.Fatalf("messages %d -> %d", before, n)
	}
	if strings.Contains(a.logs.String(), "book lunch") {
		t.Fatal("transcript was logged")
	}
	checkTranscriptionBusyAndCancel(t, a)
}

func checkTranscriptionBusyAndCancel(t *testing.T, a *testApp) {
	block := make(chan struct{})
	defer close(block)
	started := make(chan struct{})
	a.s.voice = &watch{started: started, Fake: voice.Fake{Block: block}}
	good := "Bearer " + token
	first := make(chan int)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, _ := mw.CreateFormFile("file", "n")
		fw.Write([]byte(wavHead))
		mw.Close()
		req, _ := http.NewRequestWithContext(ctx, "POST", a.ts.URL+"/transcriptions", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Authorization", good)
		_, err := http.DefaultClient.Do(req)
		if err == nil {
			first <- 1
			return
		}
		first <- 0
	}()
	<-started
	if code, ec, _ := a.upload("/transcriptions", good, []byte(wavHead)); code != 429 || ec != "busy" {
		t.Fatalf("second upload: %d %s", code, ec)
	}
	cancel() // the client leaves: the transcription must see it
	<-first
	select {
	case err := <-a.s.voice.(*watch).ended:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ended with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("transcription was not cancelled")
	}
}

// watch reports when a call starts and how it ends.
type watch struct {
	voice.Fake
	started chan struct{}
	ended   chan error
}

func (w *watch) Transcribe(ctx context.Context, b []byte) (voice.Result, error) {
	if w.ended == nil {
		w.ended = make(chan error, 1)
	}
	close(w.started)
	r, err := w.Fake.Transcribe(ctx, b)
	w.ended <- err
	return r, err
}
