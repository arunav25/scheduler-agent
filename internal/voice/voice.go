// Package voice turns an audio file into text. Transcribing has no side
// effect: it starts no run, makes no draft and writes no calendar event. The
// audio and the text are never stored or logged here.
package voice

import (
	"bytes"
	"context"
	"errors"
)

// Result is a transcript. Duration is in seconds.
type Result struct {
	Text     string  `json:"text"`
	Language string  `json:"language"`
	Duration float64 `json:"duration"`
}

// Transcriber turns audio into text.
type Transcriber interface {
	Transcribe(ctx context.Context, audio []byte) (Result, error)
}

var (
	ErrTooLong     = errors.New("voice: audio is longer than 2 minutes")
	ErrUnsupported = errors.New("voice: unsupported audio type")
	ErrUnreadable  = errors.New("voice: audio could not be read")
	ErrNoSpeech    = errors.New("voice: no speech found")
	ErrUnavailable = errors.New("voice: speech service is not available")
)

// Sniff accepts WAV, MP3, Ogg and MP4/M4A by their first bytes. The declared
// type and the file name are ignored. Nothing else may reach ffmpeg, because
// some of its formats (playlists) can open other files.
func Sniff(b []byte) error {
	switch {
	case len(b) >= 12 && bytes.Equal(b[:4], []byte("RIFF")) && bytes.Equal(b[8:12], []byte("WAVE")),
		len(b) >= 3 && bytes.Equal(b[:3], []byte("ID3")),
		len(b) >= 2 && b[0] == 0xFF && b[1]&0xE0 == 0xE0, // MP3 frame sync
		len(b) >= 4 && bytes.Equal(b[:4], []byte("OggS")),
		len(b) >= 8 && bytes.Equal(b[4:8], []byte("ftyp")):
		return nil
	}
	return ErrUnsupported
}

// Fake returns a fixed result. With Block set it waits for the channel to
// close or for ctx to end first.
type Fake struct {
	Res   Result
	Err   error
	Block <-chan struct{}
}

func (f Fake) Transcribe(ctx context.Context, _ []byte) (Result, error) {
	if f.Block != nil {
		select {
		case <-f.Block:
		case <-ctx.Done():
			return Result{}, ctx.Err()
		}
	}
	return f.Res, f.Err
}
