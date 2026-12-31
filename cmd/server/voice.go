package main

import (
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/arunav25/scheduler-agent/internal/clock"
	"github.com/arunav25/scheduler-agent/internal/voice"
)

const maxAudio = 10 << 20

// transcribe turns one audio file into text. It starts no run, makes no
// draft and writes nothing: the client shows the text and sends it as a normal
// message. The audio stays in memory. Neither it nor the text is logged.
func (s *server) transcribe(w http.ResponseWriter, r *http.Request) {
	if s.voice == nil {
		unavailable(w)
		return
	}
	// This route is slow: its own deadlines replace the server's defaults.
	// Connection deadlines are wall time by nature, so they use the real clock.
	now := clock.Real{}.Now()
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(now.Add(30 * time.Second))
	_ = rc.SetWriteDeadline(now.Add(135 * time.Second))

	audio, ok := readFilePart(w, r)
	if !ok {
		return
	}
	if err := voice.Sniff(audio); err != nil {
		writeError(w, http.StatusUnsupportedMediaType, "unsupported_audio", "Send a WAV, MP3, OGG or M4A file.")
		return
	}
	select {
	case s.voiceSlot <- struct{}{}:
		defer func() { <-s.voiceSlot }()
	default:
		writeError(w, http.StatusTooManyRequests, "busy", "Another voice note is being transcribed. Try again soon.")
		return
	}
	start := s.clk.Now()
	res, err := s.voice.Transcribe(r.Context(), audio)
	switch {
	case err == nil:
	case errors.Is(err, voice.ErrTooLong):
		writeError(w, http.StatusUnprocessableEntity, "audio_too_long", "The audio is longer than 2 minutes.")
		return
	case errors.Is(err, voice.ErrUnreadable):
		writeError(w, http.StatusUnprocessableEntity, "unreadable_audio", "The audio could not be read. Use a WAV, MP3, OGG or M4A file of up to 2 minutes.")
		return
	case errors.Is(err, voice.ErrNoSpeech):
		writeError(w, http.StatusUnprocessableEntity, "no_speech", "No speech was found in the audio.")
		return
	default:
		unavailable(w)
		return
	}
	if utf8.RuneCountInString(res.Text) > maxMessage {
		res.Text = string([]rune(res.Text)[:maxMessage])
	}
	s.log.Info("transcribed", "size", len(audio), "duration", res.Duration, "elapsed_ms", s.clk.Now().Sub(start).Milliseconds())
	writeJSON(w, http.StatusOK, res)
}

func unavailable(w http.ResponseWriter) {
	writeError(w, http.StatusServiceUnavailable, "voice_unavailable", "Voice notes are off or not ready. See the README.")
}

// readFilePart reads the part named file into memory, at most 10 MB for the
// whole body. Nothing is written to disk. It writes the error response itself.
func readFilePart(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxAudio)
	mr, err := r.MultipartReader()
	for err == nil {
		var p *multipart.Part
		if p, err = mr.NextPart(); err != nil {
			break
		}
		if p.FormName() != "file" {
			continue
		}
		var b []byte
		if b, err = io.ReadAll(p); err == nil {
			return b, true
		}
	}
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		writeError(w, http.StatusRequestEntityTooLarge, "audio_too_large", "The audio file is larger than 10 MB.")
	} else {
		writeError(w, http.StatusBadRequest, "bad_request", "Send one multipart part named file.")
	}
	return nil, false
}
