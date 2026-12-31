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

func TestNewsFeedRendering(t *testing.T) {
	s, err := NewServer(nil, nil, &config.Config{}, "test", slog.Default())
	if err != nil {
		t.Fatal(err)
	}

	posted := time.Date(2026, 4, 10, 14, 0, 0, 0, time.UTC)
	updated := time.Date(2026, 4, 10, 14, 25, 0, 0, time.UTC)
	unitID := int64(501)

	articles := []newsArticle{
		{
			ID:       17,
			Posted:   posted,
			Updated:  updated,
			LastSeen: updated,
			Headline: "Multi-vehicle crash closes eastbound lanes on I-64",
			Summary:  "Emergency crews report eastbound lanes blocked near mile marker 12 with <script>xss</script> traffic diverted.",
			newsMeta: newsMeta{
				Status:   "Active",
				Category: "Traffic",
				Severity: "High",
			},
			HistoryCount: 2,
			SourceCount:  5,
			Groups: []newsGroupAttribution{
				{GroupID: 9, Name: "Fire Dispatch 1", Count: 3},
				{GroupID: 12, Name: "EMS Ops 2", Count: 1},
				{GroupID: 15, Name: "Metro Traffic", Count: 1},
				{GroupID: 18, Name: "State Patrol", Count: 1},
			},
			Units: []newsUnitAttribution{
				{UnitID: &unitID, Label: "Engine 14", Count: 2},
				{Label: "Radio 720144", Count: 1},
			},
		},
		{
			ID:       18,
			Posted:   posted,
			Updated:  posted,
			LastSeen: posted,
			Headline: "Utility pole damage cleared on River Road",
			Summary:  "Crews report roadway reopened.",
			newsMeta: newsMeta{
				Status:   "Closed",
				Category: "Utilities",
				Severity: "Low",
			},
			SourceCount: 1,
		},
	}

	filter := newsFilter{Period: "7d", Category: "Traffic", Severity: "High", Page: 2}
	data := newsFeedPage{
		Filter:      filter,
		Periods:     newsPeriodOptions,
		Categories:  []string{"Fire", "Traffic", "Utilities", "Other"},
		Severities:  newsSeverityOptions,
		Articles:    articles,
		Total:       45,
		ActiveCount: 1,
		TotalPages:  3,
		Previous:    1,
		Next:        3,
		RangeStart:  21,
		RangeEnd:    40,
	}

	var out bytes.Buffer
	err = s.pages["news.html"].ExecuteTemplate(&out, "layout.html", pageBase{
		Title:              "News — Squelchbeat",
		NavSection:         "news",
		IsStandaloneLayout: true,
		Data:               data,
	})
	if err != nil {
		t.Fatal(err)
	}
	body := out.String()

	for _, want := range []string{
		`href="/news" aria-current="page"`,
		`href="/news/17"`,
		"Multi-vehicle crash closes eastbound lanes on I-64",
		"sb-sev--high",
		"High",
		"uvy-status--active",
		"Active",
		"Traffic",
		"sb-sev--low",
		"Closed",
		`href="/chat/tg/9"`,
		"Fire Dispatch 1",
		"+1 more",
		`href="/chat/speaker/501"`,
		"Engine 14",
		"Radio 720144",
		`href="/news/17/history"`,
		"History (3)",
		`href="/news/17/messages"`,
		"Messages (5)",
		`href="/news?category=Traffic&amp;period=7d&amp;severity=High"`,
		`href="/news?category=Traffic&amp;page=3&amp;period=7d&amp;severity=High"`,
		"&lt;script&gt;xss&lt;/script&gt;",
		`<time datetime="2026-04-10T14:25:00Z" data-time-format="datetime">2026-04-10 14:25:00 UTC</time>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("news feed missing %q", want)
		}
	}

	// Main feed must have no expandable details, audio players, or raw technical detail.
	for _, forbid := range []string{"<details", "<summary", "<audio", "/audio/turns/", "<script>xss</script>"} {
		if strings.Contains(body, forbid) {
			t.Errorf("news feed unexpectedly contained %q", forbid)
		}
	}
}

func TestNewsFeedEmptyStates(t *testing.T) {
	s, err := NewServer(nil, nil, &config.Config{}, "test", slog.Default())
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name   string
		filter newsFilter
		want   []string
	}{
		{
			name:   "default recent empty",
			filter: newsFilter{Period: "recent", Page: 1},
			want:   []string{"No active or recent stories", `href="/news?period=7d"`, `href="/news?period=all"`},
		},
		{
			name:   "filtered empty",
			filter: newsFilter{Period: "7d", Category: "Weather", Page: 1},
			want:   []string{"No stories match these filters", "Clear filters", `href="/news?period=7d"`},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			err := s.pages["news.html"].ExecuteTemplate(&out, "layout.html", pageBase{
				Title:              "News — Squelchbeat",
				NavSection:         "news",
				IsStandaloneLayout: true,
				Data: newsFeedPage{
					Filter:     tc.filter,
					Periods:    newsPeriodOptions,
					Severities: newsSeverityOptions,
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			body := out.String()
			for _, w := range tc.want {
				if !strings.Contains(body, w) {
					t.Errorf("empty state missing %q", w)
				}
			}
		})
	}
}

func TestNewsDetailTabsRendering(t *testing.T) {
	s, err := NewServer(nil, nil, &config.Config{}, "test", slog.Default())
	if err != nil {
		t.Fatal(err)
	}

	t0 := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
	t1 := time.Date(2026, 4, 10, 12, 15, 0, 0, time.UTC)
	t2 := time.Date(2026, 4, 10, 12, 30, 0, 0, time.UTC)
	uid := int64(88)

	art := newsArticle{
		ID:       42,
		Posted:   t0,
		Updated:  t2,
		LastSeen: t2,
		Headline: "Structure fire contained on Main Street",
		Summary:  "Firefighters report the fire on Main Street is now under control.",
		newsMeta: newsMeta{
			Status:   "Closed",
			Category: "Fire",
			Severity: "Critical",
		},
		HistoryCount: 1,
		SourceCount:  2,
		Groups: []newsGroupAttribution{
			{GroupID: 9, Name: "Fire Dispatch 1", Count: 2},
		},
		Units: []newsUnitAttribution{
			{UnitID: &uid, Label: "Battalion 2", Count: 1},
		},
		History: []newsRevision{
			{
				newsMeta: newsMeta{Status: "Active", Category: "Other", Severity: "High"},
				Updated:  t0,
				Headline: "Working fire reported on Main Street",
				Summary:  "Crews dispatched to smoke showing on Main Street.",
			},
		},
		Sources: []newsSource{
			{
				Index:         1,
				Turn:          101,
				Group:         9,
				TalkgroupName: "Fire Dispatch 1",
				UnitID:        &uid,
				UnitLabel:     "Battalion 2",
				DurationMs:    4200,
				Emergency:     true,
				Transcript:    "Smoke showing on Main <script>alert(1)</script>.",
				Recorded:      t0,
			},
			{
				Index:         2,
				Turn:          102,
				Group:         9,
				TalkgroupName: "Fire Dispatch 1",
				DurationMs:    3100,
				Transcript:    "Fire is now under control.",
				Recorded:      t1,
			},
		},
	}
	revs := buildArticleRevisions(art)

	t.Run("overview tab", func(t *testing.T) {
		var out bytes.Buffer
		err := s.pages["news_detail.html"].ExecuteTemplate(&out, "layout.html", pageBase{
			Title:              art.Headline + " — News — Squelchbeat",
			NavSection:         "news",
			IsStandaloneLayout: true,
			Data:               newsArticlePage{Article: art, Tab: "overview", Revisions: revs},
		})
		if err != nil {
			t.Fatal(err)
		}
		body := out.String()
		for _, want := range []string{
			`href="/news" aria-current="page"`,
			`href="/news/42" aria-current="page"`,
			`href="/news/42/history"`,
			`href="/news/42/messages"`,
			"Structure fire contained on Main Street",
			"sb-sev--critical",
			"Critical",
			"Fire",
			`href="/chat/tg/9"`,
			"Fire Dispatch 1",
			`href="/chat/speaker/88"`,
			"Battalion 2",
			"Listen to linked messages (2)",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("overview tab missing %q", want)
			}
		}
		if strings.Contains(body, "<details") {
			t.Error("overview tab should not contain <details>")
		}
	})

	t.Run("history tab", func(t *testing.T) {
		var out bytes.Buffer
		err := s.pages["news_detail.html"].ExecuteTemplate(&out, "layout.html", pageBase{
			Title:              "Revision history",
			NavSection:         "news",
			IsStandaloneLayout: true,
			Data:               newsArticlePage{Article: art, Tab: "history", Revisions: revs},
		})
		if err != nil {
			t.Fatal(err)
		}
		body := out.String()
		for _, want := range []string{
			`href="/news/42/history" aria-current="page"`,
			"Version 2",
			"Current",
			"Version 1",
			"Initial",
			"Status: Active → Closed",
			"Severity: High → Critical",
			"Category: Other → Fire",
			"Headline edited",
			"Summary updated",
			"Working fire reported on Main Street",
			"Structure fire contained on Main Street",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("history tab missing %q", want)
			}
		}
	})

	t.Run("messages tab", func(t *testing.T) {
		var out bytes.Buffer
		err := s.pages["news_detail.html"].ExecuteTemplate(&out, "layout.html", pageBase{
			Title:              "Linked messages",
			NavSection:         "news",
			IsStandaloneLayout: true,
			Data:               newsArticlePage{Article: art, Tab: "messages", Revisions: revs},
		})
		if err != nil {
			t.Fatal(err)
		}
		body := out.String()
		for _, want := range []string{
			`href="/news/42/messages" aria-current="page"`,
			`src="/audio/turns/101"`,
			`aria-label="Audio for message #1 on Fire Dispatch 1"`,
			`href="/audio/turns/101?download=1"`,
			`src="/audio/turns/102"`,
			`<time datetime="2026-04-10T12:00:00Z" data-time-format="datetime">2026-04-10 12:00:00 UTC</time>`,
			"Emergency",
			"4.2s",
			"Battalion 2",
			"Smoke showing on Main &lt;script&gt;alert(1)&lt;/script&gt;.",
			"Fire is now under control.",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("messages tab missing %q", want)
			}
		}
		if strings.Contains(body, "<script>alert(1)</script>") {
			t.Error("messages tab failed to escape script tag")
		}
	})

	t.Run("overview without radio metadata does not guess", func(t *testing.T) {
		noUnitArt := art
		noUnitArt.Units = nil
		var out bytes.Buffer
		err := s.pages["news_detail.html"].ExecuteTemplate(&out, "layout.html", pageBase{
			Title:              art.Headline,
			NavSection:         "news",
			IsStandaloneLayout: true,
			Data:               newsArticlePage{Article: noUnitArt, Tab: "overview", Revisions: revs},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "Not identified in radio metadata") {
			t.Error("expected honest fallback when no radio metadata is present")
		}
	})
}

func TestNewsFilterParsingURLsAndSQL(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/news?period=30d&category=Public+safety&severity=high&page=3", nil)
	f := parseNewsFilter(req)
	if f.Period != "30d" || f.Category != "Public safety" || f.Severity != "High" || f.Page != 3 {
		t.Fatalf("unexpected parsed filter: %+v", f)
	}

	if got := f.PageURL(4); got != "/news?category=Public+safety&page=4&period=30d&severity=High" {
		t.Errorf("PageURL(4) = %q", got)
	}
	if got := f.PageURL(1); got != "/news?category=Public+safety&period=30d&severity=High" {
		t.Errorf("PageURL(1) = %q", got)
	}
	if got := f.PeriodURL("recent"); got != "/news?category=Public+safety&severity=High" {
		t.Errorf("PeriodURL(recent) = %q", got)
	}
	if got := f.ClearFiltersURL(); got != "/news?period=30d" {
		t.Errorf("ClearFiltersURL() = %q", got)
	}

	// Default recent SQL prioritizes Active and includes 24h window.
	whereDefault, orderDefault, argsDefault := buildNewsFilterSQL(newsFilter{Period: "recent"})
	if !strings.Contains(whereDefault, "status = 'Active'") || !strings.Contains(whereDefault, "24 hours") {
		t.Errorf("unexpected recent WHERE: %q", whereDefault)
	}
	if !strings.HasPrefix(orderDefault, "(status = 'Active') DESC") {
		t.Errorf("unexpected recent ORDER: %q", orderDefault)
	}
	if len(argsDefault) != 0 {
		t.Errorf("expected 0 args for default recent, got %d", len(argsDefault))
	}

	// Scoped SQL with period + category + severity.
	whereScoped, _, argsScoped := buildNewsFilterSQL(f)
	if !strings.Contains(whereScoped, "30 days") || !strings.Contains(whereScoped, "category = $1") || !strings.Contains(whereScoped, "severity = $2") {
		t.Errorf("unexpected scoped WHERE: %q", whereScoped)
	}
	if len(argsScoped) != 2 || argsScoped[0] != "Public safety" || argsScoped[1] != "High" {
		t.Errorf("unexpected scoped args: %#v", argsScoped)
	}

	// All-time with no extra filters produces empty WHERE.
	whereAll, _, argsAll := buildNewsFilterSQL(newsFilter{Period: "all"})
	if whereAll != "" || len(argsAll) != 0 {
		t.Errorf("expected empty WHERE for all, got %q args=%#v", whereAll, argsAll)
	}

	// Invalid values fall back safely.
	badReq := httptest.NewRequest(http.MethodGet, "/news?period=bogus&severity=extreme&page=-5", nil)
	badF := parseNewsFilter(badReq)
	if badF.Period != "recent" || badF.Severity != "" || badF.Page != 1 {
		t.Fatalf("unexpected fallback filter: %+v", badF)
	}
}

func TestFormatNewsUnitLabelNoGuessing(t *testing.T) {
	cases := []struct {
		name     string
		obs, al  string
		kind, id string
		want     string
	}{
		{"observed alias wins", "Engine 14", "Truck 2", "radio_id", "720144", "Engine 14"},
		{"unit alias used when observed empty", "", "Medic 5", "radio_id", "720145", "Medic 5"},
		{"radio id prefixed honestly", "", "", "radio_id", "720144", "Radio 720144"},
		{"numeric alias matching radio_id stays Radio prefix", "720144", "", "radio_id", "720144", "Radio 720144"},
		{"callsign shown directly", "", "", "callsign", "K4XYZ", "K4XYZ"},
		{"absent metadata stays empty", "", "", "", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatNewsUnitLabel(tc.obs, tc.al, tc.kind, tc.id); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNewsCategorySortingAndTones(t *testing.T) {
	sorted := sortNewsCategories([]string{"Other", "Weather", "Fire", "Fire", "Traffic"}, "Utilities")
	want := []string{"Fire", "Traffic", "Utilities", "Weather", "Other"}
	if strings.Join(sorted, ",") != strings.Join(want, ",") {
		t.Fatalf("sortNewsCategories = %v, want %v", sorted, want)
	}

	if tone := newsCategoryTone("Other"); tone != 0 {
		t.Errorf("expected tone 0 for Other, got %d", tone)
	}
	if tone := newsCategoryTone(""); tone != 0 {
		t.Errorf("expected tone 0 for empty, got %d", tone)
	}
	t1 := newsCategoryTone("Fire")
	t2 := newsCategoryTone("fire")
	if t1 < 1 || t1 > 6 || t1 != t2 {
		t.Errorf("expected deterministic tone 1..6 for Fire, got %d and %d", t1, t2)
	}
}

func TestNewsArticleRouteValidation(t *testing.T) {
	s, err := NewServer(nil, nil, &config.Config{}, "test", slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	handler := s.Routes()

	for _, path := range []string{"/news/0", "/news/-3", "/news/notanid", "/news/42/bogus"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, rec.Code)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/news/42/overview", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/news/42" {
		t.Errorf("GET /news/42/overview = %d loc=%q, want 302 -> /news/42", rec.Code, rec.Header().Get("Location"))
	}
}

func TestNewsRangeSearch(t *testing.T) {
	f := parseNewsFilter(httptest.NewRequest("GET", "/news?q=50%25&from=2026-01-01T10:00&through=2026-01-01T10:00&category=Medical", nil))
	where, _, args := buildNewsFilterSQL(f)
	if !f.validRange() || strings.Contains(where, "now()") || !strings.Contains(where, "lower(summary)") || len(args) != 4 || args[1].(time.Time).Sub(args[0].(time.Time)) != time.Minute || args[2] != "50%" {
		t.Fatal(where, args)
	}
	if !strings.Contains(f.PageURL(2), "through=") || strings.Contains(f.PeriodURL("7d"), "from=") || f.ClearFiltersURL() != "/news" {
		t.Fatal(f)
	}
	f.Through = "2025-01-01T00:00"
	if f.validRange() {
		t.Fatal("reversed range")
	}
}
