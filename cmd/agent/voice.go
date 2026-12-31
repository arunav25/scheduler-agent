package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"time"
)

const maxAudio = 10 << 20

type transcript struct {
	Text     string  `json:"text"`
	Language string  `json:"language"`
	Duration float64 `json:"duration"`
}

// sendVoice transcribes a file, lets the user check the text, and sends it as
// a normal message. Nothing is sent until the user chooses to.
func (c *cli) sendVoice(ctx context.Context, path string) error {
	text, ok, err := c.voiceNote(ctx, path)
	if err != nil || !ok {
		return err
	}
	return c.send(ctx, text)
}

// voiceNote shows the transcript and asks: send, edit or discard. ok is false
// when the text is not to be sent. A transcribing error is shown and is not
// an error of the session.
func (c *cli) voiceNote(ctx context.Context, path string) (text string, ok bool, err error) {
	audio, rerr := readAudio(path)
	if rerr != nil {
		fmt.Fprintln(c.out, "Not transcribed:", clean(rerr.Error()))
		return "", false, nil
	}
	fmt.Fprintln(c.out, "Transcribing...")
	tr, terr := c.api.transcribe(ctx, audio)
	if terr != nil {
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		fmt.Fprintln(c.out, "Not transcribed:", clean(terr.Error()))
		return "", false, nil
	}
	fmt.Fprintf(c.out, "Heard (%s, %.1f s):\n", clean(tr.Language), tr.Duration)
	printText(c.out, tr.Text)
	text = tr.Text
	for {
		fmt.Fprint(c.out, "Send, edit or discard? (s/e/d): ")
		line, rerr := c.in.read(ctx)
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "s", "send":
			return text, true, nil
		case "e", "edit":
			fmt.Fprint(c.out, "Text: ")
			edited, rerr := c.in.read(ctx)
			if ctx.Err() != nil {
				return "", false, ctx.Err()
			}
			if edited = strings.TrimSpace(edited); edited != "" {
				return edited, true, nil
			}
			if rerr != nil {
				return "", false, nil
			}
			fmt.Fprintln(c.out, "The text is empty.")
			continue
		case "d", "discard":
			fmt.Fprintln(c.out, "Discarded. Nothing was sent.")
			return "", false, nil
		}
		if rerr != nil { // input ended
			fmt.Fprintln(c.out, "\nDiscarded. Nothing was sent.")
			return "", false, nil
		}
	}
}

// readAudio reads a file of at most 10 MB.
func readAudio(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("the file cannot be opened")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxAudio+1))
	if err != nil {
		return nil, errors.New("the file cannot be read")
	}
	if len(b) > maxAudio {
		return nil, errors.New("the file is larger than 10 MB")
	}
	return b, nil
}

// transcribe uploads audio. It has its own client: the server may take two
// minutes. The file name is fixed, so the real name never leaves the machine.
func (c *client) transcribe(ctx context.Context, audio []byte) (transcript, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "audio")
	_, _ = fw.Write(audio)
	_ = mw.Close()
	req, err := c.request(ctx, "POST", "/transcriptions", &body)
	if err != nil {
		return transcript{}, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := (&http.Client{Timeout: 150 * time.Second}).Do(req)
	if err != nil {
		return transcript{}, errors.New("the server is not reachable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error struct{ Message string }
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&e)
		return transcript{}, fmt.Errorf("%s (%d)", e.Error.Message, resp.StatusCode)
	}
	var tr transcript
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tr); err != nil {
		return transcript{}, errors.New("the server's answer was not understood")
	}
	return tr, nil
}
