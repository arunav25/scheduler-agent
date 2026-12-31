package voice

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWhisper(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		body   string
		want   Result
		err    error
	}{
		{"clean", 200, `{"text":"book lun\nch tomorrow","language":"hindi","duration":4.2}`, Result{"book lunch tomorrow", "hindi", 4.2}, nil},
		{"ffmpeg failed", 500, `{"error":"FFmpeg conversion failed."}`, Result{}, ErrUnreadable},
		{"empty", 200, `{"text":" \n","language":"en","duration":3}`, Result{}, ErrNoSpeech},
	} {
		func() {
			var fields map[string]string
			var name string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/inference" {
					t.Errorf("path %s", r.URL.Path)
				}
				if err := r.ParseMultipartForm(1 << 20); err != nil {
					t.Error(err)
					return
				}
				fields = map[string]string{}
				for k, v := range r.MultipartForm.Value {
					fields[k] = v[0]
				}
				f, h, _ := r.FormFile("file")
				b, _ := io.ReadAll(f)
				name = h.Filename
				if string(b) != "RIFF....WAVE" {
					t.Errorf("audio %q", b)
				}
				w.WriteHeader(c.status)
				io.WriteString(w, c.body)
			}))
			defer ts.Close()
			got, err := NewWhisper(ts.URL).Transcribe(context.Background(), []byte("RIFF....WAVE"))
			if !errors.Is(err, c.err) || got != c.want {
				t.Fatalf("%s: got %+v, %v; want %+v, %v", c.name, got, err, c.want, c.err)
			}
			if name != "audio" || fields["response_format"] != "verbose_json" || fields["duration"] != "121000" || fields["language"] != "auto" {
				t.Fatalf("%s: name %q fields %v", c.name, name, fields)
			}
			if _, ok := fields["translate"]; ok {
				t.Fatal("translate must not be sent")
			}
		}()
	}
}
