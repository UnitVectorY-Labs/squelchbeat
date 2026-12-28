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

func TestCleanTranscriptForLanguageDropsJunkHallucinations(t *testing.T) {
	cases := []struct {
		name string
		in   string
		lang string
		want string
	}{
		{name: "chinese hallucination default lang", in: "嗯。", lang: "", want: ""},
		{name: "chinese hallucination en", in: "看了吗？", lang: "en", want: ""},
		{name: "mixed latin and chinese hallucination", in: "Quick,哪里播？", lang: "en", want: ""},
		{name: "thai hallucination", in: "คือใช่ไหม", lang: "", want: ""},
		{name: "punctuation only", in: " ... ? — ", lang: "en", want: ""},
		{name: "blank audio marker only", in: "[BLANK_AUDIO] (silence)", lang: "en", want: ""},
		{name: "normal english preserved", in: "Unit 42, ten-four, copy.", lang: "en", want: "Unit 42, ten-four, copy."},
		{name: "accented latin preserved", in: "Unit 12 to José, copy.", lang: "en", want: "Unit 12 to José, copy."},
		{name: "explicit chinese lang preserved", in: "收到，明白。", lang: "zh", want: "收到，明白。"},
	}

	for _, tc := range cases {
		if got := CleanTranscriptForLanguage(tc.in, tc.lang); got != tc.want {
			t.Errorf("%s: CleanTranscriptForLanguage(%q, %q) = %q, want %q", tc.name, tc.in, tc.lang, got, tc.want)
		}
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
