package web

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/UnitVectorY-Labs/squelchbeat/internal/config"
)

func TestTalkgroupCatalogLoadAndEnrich(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "talkgroups.json")
	content := `{
  "systems": [
    {
      "slugs": ["alpha", "alpha-east"],
      "groups": [
        {
          "name": "Fire",
          "talkgroups": [
            {"num": 201, "name": "City Fire Dispatch 1", "description": "Primary dispatch"},
            {"num": 202, "name": "City Fire Ops 2"}
          ]
        },
        {
          "name": "Transit",
          "talkgroups": [
            {"channel_key": "bus-1", "name": "Metro Bus Control"}
          ]
        }
      ]
    }
  ]
}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer(nil, nil, &config.Config{TalkgroupsFile: path}, "test", slog.Default())
	if err != nil {
		t.Fatalf("NewServer with catalog failed: %v", err)
	}

	tg := TalkgroupView{
		ID:           10,
		SystemSlug:   "alpha-east",
		SystemName:   "Alpha East",
		TalkgroupNum: 201,
		AlphaTag:     "OLD_TAG",
	}
	srv.enrichTalkgroup(&tg)
	if tg.DisplayTitle() != "City Fire Dispatch 1" {
		t.Fatalf("expected enriched title, got %q", tg.DisplayTitle())
	}
	if tg.Group != "Fire" || tg.EffectiveGroup() != "Fire" {
		t.Fatalf("expected group Fire, got group=%q eff=%q", tg.Group, tg.EffectiveGroup())
	}
	if tg.Description != "Primary dispatch" {
		t.Fatalf("expected description, got %q", tg.Description)
	}

	bus := TalkgroupView{
		ID:         11,
		SystemSlug: "alpha",
		SystemName: "Alpha",
		ChannelKey: "bus-1",
	}
	srv.enrichTalkgroup(&bus)
	if bus.DisplayTitle() != "Metro Bus Control" || bus.Group != "Transit" {
		t.Fatalf("channel_key lookup failed: %+v", bus)
	}

	call := CallView{SystemSlug: "alpha", TalkgroupNum: 202, TalkgroupLabel: "TG 202"}
	srv.enrichCall(&call)
	if call.TalkgroupLabel != "City Fire Ops 2" || call.EffectiveGroup() != "Fire" {
		t.Fatalf("enrichCall failed: %+v", call)
	}

	ev := ActivityEventView{SystemSlug: "alpha", TalkgroupNum: 201, TalkgroupLabel: "TG 201"}
	srv.enrichActivity(&ev)
	if ev.TalkgroupLabel != "City Fire Dispatch 1" || ev.Group != "Fire" {
		t.Fatalf("enrichActivity failed: %+v", ev)
	}
}

func TestGroupChannelsSubgroupsAndTemplateRender(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "talkgroups.json")
	content := `{
  "systems": [
    {
      "slug": "alpha",
      "groups": [
        {
          "name": "Law",
          "talkgroups": [{"num": 51, "name": "North PD Dispatch"}]
        },
        {
          "name": "Fire",
          "talkgroups": [
            {"num": 201, "name": "Fire Dispatch 1"},
            {"num": 202, "name": "Fire Ops 2"}
          ]
        }
      ]
    }
  ]
}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(nil, nil, &config.Config{TalkgroupsFile: path}, "test", slog.Default())
	if err != nil {
		t.Fatal(err)
	}

	tgs := []TalkgroupView{
		{ID: 1, SystemSlug: "alpha", SystemName: "Alpha P25", TalkgroupNum: 999, RecentCount: 2},
		{ID: 2, SystemSlug: "alpha", SystemName: "Alpha P25", TalkgroupNum: 202, RecentCount: 5},
		{ID: 3, SystemSlug: "alpha", SystemName: "Alpha P25", TalkgroupNum: 51, RecentCount: 12},
		{ID: 4, SystemSlug: "alpha", SystemName: "Alpha P25", TalkgroupNum: 201, RecentCount: 8},
		{ID: 5, SystemSlug: "beta", SystemName: "Beta DMR", TalkgroupNum: 100, AlphaTag: "Site Ops", RecentCount: 3},
	}
	for i := range tgs {
		srv.enrichTalkgroup(&tgs[i])
	}

	groups := groupChannels(tgs, srv.talkgroups)
	if len(groups) != 2 {
		t.Fatalf("expected 2 system groups, got %d", len(groups))
	}

	alpha := groups[0]
	if len(alpha.Subgroups) != 3 {
		t.Fatalf("expected 3 subgroups (Law, Fire, Other), got %d: %+v", len(alpha.Subgroups), alpha.Subgroups)
	}
	if alpha.Subgroups[0].Name != "Law" || alpha.Subgroups[1].Name != "Fire" || alpha.Subgroups[2].Name != "Other" {
		t.Fatalf("unexpected subgroup order: %q, %q, %q", alpha.Subgroups[0].Name, alpha.Subgroups[1].Name, alpha.Subgroups[2].Name)
	}
	if alpha.Subgroups[1].Channels[0].TalkgroupNum != 201 || alpha.Subgroups[1].Channels[1].TalkgroupNum != 202 {
		t.Fatalf("expected Fire channels in catalog order 201, 202; got %d, %d", alpha.Subgroups[1].Channels[0].TalkgroupNum, alpha.Subgroups[1].Channels[1].TalkgroupNum)
	}

	// Unconfigured system stays flat with no subgroups.
	beta := groups[1]
	if len(beta.Subgroups) != 0 || len(beta.Channels) != 1 {
		t.Fatalf("expected unconfigured system to stay flat, got subgroups=%d channels=%d", len(beta.Subgroups), len(beta.Channels))
	}

	// Verify chat template renders subgroups cleanly.
	var out bytes.Buffer
	base := pageBase{
		Title:        "Chat — Squelchbeat",
		NavSection:   "chat",
		IsChatLayout: true,
		Data: map[string]any{
			"Window": "24h",
			"Groups": groups,
		},
	}
	if err := srv.pages["chat.html"].ExecuteTemplate(&out, "layout.html", base); err != nil {
		t.Fatalf("render chat.html failed: %v", err)
	}
	html := out.String()
	for _, want := range []string{`class="sb-ch-subgroup"`, "North PD Dispatch", "Fire Dispatch 1", "Other", "Site Ops"} {
		if !strings.Contains(html, want) {
			t.Errorf("rendered chat.html missing %q", want)
		}
	}
}

func TestTalkgroupCatalogValidationErrors(t *testing.T) {
	if cat, err := LoadTalkgroupCatalog(""); err != nil || cat != nil {
		t.Fatalf("empty path should return nil, nil; got %v, %v", cat, err)
	}
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte(`{"systems":[{"groups":[{"name":"X","talkgroups":[{"num":1}]}]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadTalkgroupCatalog(bad); err == nil {
		t.Fatal("expected error for system without slug or slugs")
	}
}
