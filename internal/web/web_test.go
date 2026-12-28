package web

import (
	"bytes"
	"log/slog"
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
				`id="time-format"`,
				`value="local-12"`,
				`value="local-24"`,
				`value="utc"`,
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
	}
}
