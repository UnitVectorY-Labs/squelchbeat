package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const maxSTTResponseBytes = 1 << 20 // 1 MiB

// STTErrorKind classifies STT failures for retry and provider-gate handling.
type STTErrorKind int

const (
	STTErrorPermanent STTErrorKind = iota
	STTErrorTransient
	STTErrorAuth
)

// STTError wraps an STT failure with its classification and optional Retry-After.
type STTError struct {
	Kind       STTErrorKind
	StatusCode int
	RetryAfter time.Duration
	Message    string
}

func (e *STTError) Error() string {
	return e.Message
}

// STTClient invokes an OpenAI-compatible /v1/audio/transcriptions endpoint.
type STTClient struct {
	APIURL     string
	APIKey     string
	Model      string
	Language   string
	HTTPClient *http.Client
}

// NewSTTClient constructs an STTClient from configuration.
func NewSTTClient(apiURL, apiKey, model, language string, timeoutSec int) *STTClient {
	if timeoutSec <= 0 {
		timeoutSec = 60
	}
	return &STTClient{
		APIURL:   strings.TrimSpace(apiURL),
		APIKey:   strings.TrimSpace(apiKey),
		Model:    strings.TrimSpace(model),
		Language: strings.TrimSpace(language),
		HTTPClient: &http.Client{
			Timeout: time.Duration(timeoutSec) * time.Second,
		},
	}
}

// Configured reports whether STT is enabled.
func (c *STTClient) Configured() bool {
	return c != nil && c.APIURL != ""
}

// TranscribeResult holds cleaned text, latency, and any echo diagnostic.
type TranscribeResult struct {
	Text       string
	Model      string
	DurationMs int
	EchoRetry  bool
	Diagnostic string
}

// Transcribe sends WAV audio to the STT endpoint, cleans non-speech markers,
// detects prompt echoes, and retries once without prompt if echo is detected.
func (c *STTClient) Transcribe(ctx context.Context, filename string, wavBytes []byte, prompt string) (TranscribeResult, error) {
	start := time.Now()
	rawText, err := c.callOnce(ctx, filename, wavBytes, prompt)
	if err != nil {
		return TranscribeResult{}, err
	}
	cleaned := CleanTranscriptForLanguage(rawText, c.Language)
	echoRetry := false
	diag := ""

	if prompt != "" && cleaned != "" && IsPromptEcho(cleaned, prompt) {
		echoRetry = true
		retryText, err := c.callOnce(ctx, filename, wavBytes, "")
		if err != nil {
			return TranscribeResult{}, err
		}
		cleanedRetry := CleanTranscriptForLanguage(retryText, c.Language)
		if cleanedRetry != "" && IsPromptEcho(cleanedRetry, prompt) {
			cleaned = ""
			diag = "persistent_prompt_echo"
		} else {
			cleaned = cleanedRetry
		}
	}

	return TranscribeResult{
		Text:       cleaned,
		Model:      c.Model,
		DurationMs: int(time.Since(start).Milliseconds()),
		EchoRetry:  echoRetry,
		Diagnostic: diag,
	}, nil
}

func (c *STTClient) callOnce(ctx context.Context, filename string, wavBytes []byte, prompt string) (string, error) {
	if !c.Configured() {
		return "", &STTError{Kind: STTErrorTransient, Message: "STT endpoint not configured"}
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", filename)
	if err != nil {
		return "", &STTError{Kind: STTErrorPermanent, Message: fmt.Sprintf("create form file: %v", err)}
	}
	if _, err := part.Write(wavBytes); err != nil {
		return "", &STTError{Kind: STTErrorPermanent, Message: fmt.Sprintf("write wav part: %v", err)}
	}
	if c.Model != "" {
		_ = mw.WriteField("model", c.Model)
	}
	_ = mw.WriteField("response_format", "json")
	if c.Language != "" {
		_ = mw.WriteField("language", c.Language)
	}
	if prompt != "" {
		_ = mw.WriteField("prompt", prompt)
	}
	if err := mw.Close(); err != nil {
		return "", &STTError{Kind: STTErrorPermanent, Message: fmt.Sprintf("close multipart: %v", err)}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.APIURL, &body)
	if err != nil {
		return "", &STTError{Kind: STTErrorPermanent, Message: fmt.Sprintf("build stt request: %v", err)}
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return "", err
		}
		return "", &STTError{Kind: STTErrorTransient, Message: fmt.Sprintf("stt transport error: %v", err)}
	}
	defer func() { _ = resp.Body.Close() }()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxSTTResponseBytes+1))
	if err != nil {
		return "", &STTError{Kind: STTErrorTransient, Message: fmt.Sprintf("read stt response: %v", err)}
	}
	if len(respBytes) > maxSTTResponseBytes {
		return "", &STTError{Kind: STTErrorPermanent, StatusCode: resp.StatusCode, Message: "stt response exceeds 1 MiB limit"}
	}

	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return "", &STTError{Kind: STTErrorAuth, StatusCode: resp.StatusCode, Message: fmt.Sprintf("stt auth failed (%d)", resp.StatusCode)}
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return "", &STTError{
			Kind:       STTErrorTransient,
			StatusCode: resp.StatusCode,
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
			Message:    fmt.Sprintf("stt transient error (%d): %s", resp.StatusCode, truncateString(string(respBytes), 200)),
		}
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return "", &STTError{
			Kind:       STTErrorPermanent,
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("stt rejected request (%d): %s", resp.StatusCode, truncateString(string(respBytes), 200)),
		}
	}

	var parsed struct {
		Text *string `json:"text"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil || parsed.Text == nil {
		return "", &STTError{Kind: STTErrorPermanent, StatusCode: resp.StatusCode, Message: "stt response missing JSON string 'text'"}
	}
	return *parsed.Text, nil
}

func parseRetryAfter(val string) time.Duration {
	val = strings.TrimSpace(val)
	if val == "" {
		return 0
	}
	if secs, err := strconv.Atoi(val); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(val); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

var nonSpeechMarkerRe = regexp.MustCompile(`(?i)\[(?:blank[_\s-]*audio|silence|no[_\s-]*speech|inaudible|static|noise|music|beep|tone)\]|\((?:blank[_\s-]*audio|silence|no[_\s-]*speech|inaudible|static|noise|music|beep|tone)\)`)
var multiSpaceRe = regexp.MustCompile(`\s+`)

// CleanTranscript strips recognized non-speech markers without removing arbitrary bracketed spoken content.
// Transcripts containing only punctuation or whitespace are normalized to the empty string.
func CleanTranscript(s string) string {
	s = nonSpeechMarkerRe.ReplaceAllString(s, " ")
	s = multiSpaceRe.ReplaceAllString(strings.TrimSpace(s), " ")
	if !hasLetterOrDigit(s) {
		return ""
	}
	return s
}

// CleanTranscriptForLanguage runs CleanTranscript and additionally drops non-Latin script
// ASR hallucinations (e.g. CJK, Thai, Cyrillic, Arabic) when the configured language is
// empty (default English) or a Latin-script language.
func CleanTranscriptForLanguage(s, language string) string {
	s = CleanTranscript(s)
	if s == "" {
		return ""
	}
	if expectsLatinScript(language) && containsNonLatinLetter(s) {
		return ""
	}
	return s
}

func hasLetterOrDigit(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

func containsNonLatinLetter(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) && !unicode.Is(unicode.Latin, r) {
			return true
		}
	}
	return false
}

func expectsLatinScript(language string) bool {
	lang := strings.ToLower(strings.TrimSpace(language))
	if lang == "" {
		return true
	}
	primary, _, _ := strings.Cut(lang, "-")
	primary, _, _ = strings.Cut(primary, "_")
	switch primary {
	case "en", "es", "fr", "de", "it", "pt", "nl", "sv", "no", "nb", "nn", "da", "fi", "pl", "cs", "sk", "ro", "hu", "tr", "vi", "id", "ms", "tl", "af", "ca", "eu", "gl", "hr", "sl", "et", "lv", "lt", "is", "ga", "cy", "mt", "sq":
		return true
	default:
		return false
	}
}

// IsPromptEcho detects prompt leakage via full prompt match, 4-gram overlap,
// or distinctive 3-gram overlap of at least 22 characters.
func IsPromptEcho(transcript, prompt string) bool {
	tNorm := normalizeWords(transcript)
	pNorm := normalizeWords(prompt)
	if len(tNorm) == 0 || len(pNorm) == 0 {
		return false
	}

	tJoined := strings.Join(tNorm, " ")
	pJoined := strings.Join(pNorm, " ")
	if strings.Contains(tJoined, pJoined) || (len(tJoined) >= 16 && strings.Contains(pJoined, tJoined)) {
		return true
	}

	// Build 4-gram and >=22-char 3-gram sets from prompt.
	p4 := make(map[string]struct{})
	for i := 0; i+4 <= len(pNorm); i++ {
		p4[strings.Join(pNorm[i:i+4], " ")] = struct{}{}
	}
	for i := 0; i+4 <= len(tNorm); i++ {
		if _, ok := p4[strings.Join(tNorm[i:i+4], " ")]; ok {
			return true
		}
	}

	p3 := make(map[string]struct{})
	for i := 0; i+3 <= len(pNorm); i++ {
		g := strings.Join(pNorm[i:i+3], " ")
		if len(g) >= 22 {
			p3[g] = struct{}{}
		}
	}
	for i := 0; i+3 <= len(tNorm); i++ {
		g := strings.Join(tNorm[i:i+3], " ")
		if len(g) >= 22 {
			if _, ok := p3[g]; ok {
				return true
			}
		}
	}
	return false
}

func normalizeWords(s string) []string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		} else {
			b.WriteByte(' ')
		}
	}
	return strings.Fields(b.String())
}

func truncateString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

// ResolveSTTPrompt implements precedence: talkgroup -> system -> global.
// Nil inherits; explicit empty string disables prompting.
func ResolveSTTPrompt(tgPrompt, sysPrompt *string, globalPrompt string) string {
	if tgPrompt != nil {
		return *tgPrompt
	}
	if sysPrompt != nil {
		return *sysPrompt
	}
	return globalPrompt
}
