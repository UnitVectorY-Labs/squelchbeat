package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestCleanTranscriptAndPromptEcho(t *testing.T) {
	if got := CleanTranscript("  [BLANK_AUDIO] Unit 12 (silence) copy [Code 4]  "); got != "Unit 12 copy [Code 4]" {
		t.Fatalf("unexpected cleaned transcript: %q", got)
	}

	prompt := "English municipal public safety and transit dispatch radio transmission."
	if !IsPromptEcho("municipal public safety and transit", prompt) {
		t.Fatal("expected 4-gram prompt echo to be detected")
	}
	if !IsPromptEcho("dispatch radio transmission", prompt) {
		t.Fatal("expected >=22-char 3-gram prompt echo to be detected")
	}
	if IsPromptEcho("Unit 42 en route to main street", prompt) {
		t.Fatal("normal radio traffic should not be flagged as prompt echo")
	}
}

func TestSTTClientEchoRetry(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		_ = r.ParseMultipartForm(4 << 20)
		prompt := r.FormValue("prompt")
		w.Header().Set("Content-Type", "application/json")
		if n == 1 && prompt != "" {
			_ = json.NewEncoder(w).Encode(map[string]string{"text": "English municipal public safety and transit dispatch"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "Ten four, copy."})
	}))
	defer srv.Close()

	client := NewSTTClient(srv.URL, "", "test-model", "en", 10)
	res, err := client.Transcribe(context.Background(), "turn.wav", []byte("RIFFfake"), "English municipal public safety and transit dispatch")
	if err != nil {
		t.Fatalf("Transcribe failed: %v", err)
	}
	if !res.EchoRetry || res.Text != "Ten four, copy." {
		t.Fatalf("unexpected result: %+v", res)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 STT calls (initial + retry), got %d", calls.Load())
	}
}
