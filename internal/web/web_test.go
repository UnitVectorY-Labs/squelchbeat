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
