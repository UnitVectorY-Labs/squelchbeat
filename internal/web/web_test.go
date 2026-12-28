package web

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/UnitVectorY-Labs/squelchbeat/internal/config"
)

func TestWebTemplatesCompileAndHelpers(t *testing.T) {
	cfg := &config.Config{
		WebAddr:      ":8081",
		WebAudioMode: "proxy",
	}
	srv, err := NewServer(nil, nil, cfg, "test", slog.Default())
	if err != nil {
		t.Fatalf("NewServer failed (template compilation): %v", err)
	}
	if len(srv.pages) < 10 {
		t.Fatalf("expected >= 10 compiled templates, got %d", len(srv.pages))
	}

	// Single-range parser checks
	s, e, ok := parseSingleRange("0-99", 1000)
	if !ok || s != 0 || e != 99 {
		t.Fatalf("expected 0-99, got %d-%d ok=%v", s, e, ok)
	}
	s, e, ok = parseSingleRange("500-", 1000)
	if !ok || s != 500 || e != 999 {
		t.Fatalf("expected 500-999, got %d-%d ok=%v", s, e, ok)
	}
	s, e, ok = parseSingleRange("-100", 1000)
	if !ok || s != 900 || e != 999 {
		t.Fatalf("expected 900-999, got %d-%d ok=%v", s, e, ok)
	}
	if _, _, ok := parseSingleRange("1000-1100", 1000); ok {
		t.Fatal("expected unsatisfiable range to fail")
	}

	// Chat cursor round-trip
	cur := ChatCursor{OccurredAt: time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC), Kind: "turn", ItemID: 42}
	dec, err := decodeChatCursor(encodeChatCursor(cur))
	if err != nil || dec.ItemID != 42 || dec.Kind != "turn" {
		t.Fatalf("cursor round-trip failed: %+v err=%v", dec, err)
	}
}

func TestFeedFragment(t *testing.T) {
	srv, err := NewServer(nil, nil, &config.Config{}, "test", slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	base := pageBase{Title: "Test", IsChatLayout: true, Data: map[string]any{"ActiveTG": &TalkgroupView{ID: 7}, "Window": "6h"}}
	for _, name := range []string{"layout.html", "feed"} {
		var out bytes.Buffer
		if err := srv.pages["chat.html"].ExecuteTemplate(&out, name, base); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"sidebar", "player-dock", "feed-scroll"} {
			want := 1
			if name == "feed" && id != "feed-scroll" {
				want = 0
			}
			if strings.Count(out.String(), `id="`+id+`"`) != want {
				t.Errorf("%s: unexpected %s count", name, id)
			}
		}
	}
}

func TestTemplatesEmitSemanticTimestampsAndTimeSelector(t *testing.T) {
	srv, err := NewServer(nil, nil, &config.Config{}, "test", slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	ts := time.Date(2026, 4, 1, 16, 5, 9, 0, time.UTC)
	iso := "2026-04-01T16:05:09Z"

	cases := []struct {
		tmpl string
		data map[string]any
		want []string
	}{
		{
			tmpl: "overview.html",
			data: map[string]any{
				"Stats":      OverviewStats{},
				"Collectors": []CollectorView{},
				"Recent": []CallView{{
					ID:              "c1",
					SystemSlug:      "sys",
					SystemName:      "Sys",
					TalkgroupID:     1,
					TalkgroupLabel:  "Dispatch",
					StartedAt:       ts,
					HasCroppedAudio: true,
				}},
			},
			want: []string{
				`href="/settings"`,
				`aria-label="Settings"`,
				`data-sort="` + iso + `"`,
				`<time datetime="` + iso + `" data-time-format="time">16:05:09</time>`,
				`data-play-time="` + iso + `"`,
			},
		},
		{
			tmpl: "activity.html",
			data: map[string]any{
				"Events": []ActivityEventView{{
					SystemSlug:     "sys",
					SystemName:     "Sys",
					TalkgroupID:    1,
					TalkgroupLabel: "Dispatch",
					OccurredAt:     ts,
					DerivedStatus:  "recorded_clear",
				}},
			},
			want: []string{
				`data-sort="` + iso + `"`,
				`<time datetime="` + iso + `" data-time-format="datetime">2026-04-01 16:05:09 UTC</time>`,
			},
		},
		{
			tmpl: "chat.html",
			data: map[string]any{
				"Window":   "24h",
				"ActiveTG": &TalkgroupView{ID: 7, SystemSlug: "sys", SystemName: "Sys", TalkgroupNum: 100},
				"Items": []ChatTimelineItem{{
					Kind:         "turn",
					ItemID:       99,
					CallID:       "c1",
					OccurredAt:   ts,
					SpeakerLabel: "Unit 1",
					AudioURL:     "/audio/turns/99",
					DurationMs:   2500,
				}},
			},
			want: []string{
				`<time class="sb-msg-time" datetime="` + iso + `" data-time-format="time">16:05:09 UTC</time>`,
				`data-play-time="` + iso + `"`,
				`data-play-time-format="time"`,
			},
		},
	}

	for _, tc := range cases {
		var out bytes.Buffer
		if err := srv.pages[tc.tmpl].ExecuteTemplate(&out, "layout.html", pageBase{
			Title:        "Test",
			IsChatLayout: tc.tmpl == "chat.html",
			Data:         tc.data,
		}); err != nil {
			t.Fatalf("%s render failed: %v", tc.tmpl, err)
		}
		body := out.String()
		for _, want := range tc.want {
			if !strings.Contains(body, want) {
				t.Errorf("%s: missing %q", tc.tmpl, want)
			}
		}
		if strings.Contains(body, `id="sys-filter"`) {
			t.Errorf("%s: unexpected redundant sys-filter dropdown", tc.tmpl)
		}
	}
}

func TestSettingsPageRenderingAndCookies(t *testing.T) {
	srv, err := NewServer(nil, nil, &config.Config{}, "test", slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	handler := srv.Routes()

	// Default cookies (absent): local-12 selected, hide-encrypted checked, gear active.
	req := httptest.NewRequest(http.MethodGet, "/settings", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /settings status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`href="/settings" class="icon-button" aria-label="Settings" title="Settings" aria-current="page"`,
		`id="time-format"`,
		`<option value="local-12" selected>Local 12h</option>`,
		`<option value="local-24">Local 24h</option>`,
		`<option value="utc">UTC</option>`,
		`id="settings-time-preview"`,
		`id="hide-encrypted" name="hide_encrypted" type="checkbox" checked`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /settings (default): missing %q", want)
		}
	}
	if strings.Contains(body, `id="sys-filter"`) {
		t.Error("GET /settings should not contain sys-filter")
	}

	// Explicit cookies: utc selected, hide-encrypted unchecked.
	req2 := httptest.NewRequest(http.MethodGet, "/settings", nil)
	req2.AddCookie(&http.Cookie{Name: timeFormatCookieName, Value: "utc"})
	req2.AddCookie(&http.Cookie{Name: hideEncryptedCookieName, Value: "0"})
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET /settings (cookies) status = %d, want 200", rec2.Code)
	}
	body2 := rec2.Body.String()
	if !strings.Contains(body2, `<option value="utc" selected>UTC</option>`) {
		t.Error("GET /settings (cookies): expected utc selected")
	}
	if strings.Contains(body2, `id="hide-encrypted" name="hide_encrypted" type="checkbox" checked`) {
		t.Error("GET /settings (cookies): expected hide-encrypted unchecked when cookie=0")
	}
}

func TestEncryptedChannelFiltering(t *testing.T) {
	tgs := []TalkgroupView{
		{ID: 1, AlphaTag: "Louisville Fire Dispatch 1", CryptoClass: "clear", ClearCallCount: 500, EncryptedEventCount: 0},
		{ID: 2, AlphaTag: "Suburban Fire Dispatch 5", CryptoClass: "mixed", ClearCallCount: 3143, EncryptedEventCount: 5},
		{ID: 3, AlphaTag: "LMPD 1 (Enc)", CryptoClass: "encrypted", ClearCallCount: 0, EncryptedEventCount: 6980},
		{ID: 4, AlphaTag: "Law TG 100 (Enc)", CryptoClass: "mixed", ClearCallCount: 11, EncryptedEventCount: 2924},
		{ID: 5, AlphaTag: "Oldham PD 2 (Enc?)", CryptoClass: "mixed", ClearCallCount: 2, EncryptedEventCount: 115},
		{ID: 6, AlphaTag: "TG 98", CryptoClass: "mixed", ClearCallCount: 5, EncryptedEventCount: 244},
		{ID: 7, AlphaTag: "Tagged Only (Enc)", CryptoClass: "clear", ClearCallCount: 10, EncryptedEventCount: 0},
	}

	filtered := filterNonEncryptedChannels(tgs)
	if len(filtered) != 2 {
		t.Fatalf("expected 2 non-encrypted channels, got %d: %+v", len(filtered), filtered)
	}
	if filtered[0].ID != 1 || filtered[1].ID != 2 {
		t.Fatalf("unexpected remaining IDs: %d, %d", filtered[0].ID, filtered[1].ID)
	}

	// Cookie helper checks
	reqDefault := httptest.NewRequest(http.MethodGet, "/chat", nil)
	if !readHideEncryptedCookie(reqDefault) {
		t.Error("expected default hide-encrypted to be true")
	}
	reqOff := httptest.NewRequest(http.MethodGet, "/chat", nil)
	reqOff.AddCookie(&http.Cookie{Name: hideEncryptedCookieName, Value: "0"})
	if readHideEncryptedCookie(reqOff) {
		t.Error("expected hide-encrypted=0 cookie to return false")
	}
	reqOn := httptest.NewRequest(http.MethodGet, "/chat", nil)
	reqOn.AddCookie(&http.Cookie{Name: hideEncryptedCookieName, Value: "1"})
	if !readHideEncryptedCookie(reqOn) {
		t.Error("expected hide-encrypted=1 cookie to return true")
	}
}

func TestCoverageTemplateUsesSemanticColors(t *testing.T) {
	srv, err := NewServer(nil, nil, &config.Config{}, "test", slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = srv.pages["coverage.html"].ExecuteTemplate(&out, "layout.html", pageBase{
		Title:      "Coverage — Squelchbeat",
		NavSection: "monitor",
		SubTab:     "coverage",
		Data: map[string]any{
			"Window":  "24h",
			"Freqs":   []CoverageFreqRow{},
			"Buckets": []CoverageBucket{},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	body := out.String()
	for _, want := range []string{
		`--key:var(--uvy-ok)">Recorded`,
		`--key:var(--uvy-danger)">Encrypted`,
		`--key:var(--uvy-warn)">Out of band`,
		`--key:var(--uvy-info)">In band, unrecorded`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("coverage.html: missing %q", want)
		}
	}
	if strings.Contains(body, `id="sys-filter"`) {
		t.Error("coverage.html: unexpected redundant sys-filter dropdown")
	}
}
