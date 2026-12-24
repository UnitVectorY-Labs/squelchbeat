package web

import (
	"bytes"
	"html"
	"log/slog"
	"net/url"
	"strings"
	"testing"

	"github.com/UnitVectorY-Labs/squelchbeat/internal/config"
)

func TestRecordingsNavigationPreservesScope(t *testing.T) {
	f := RecordingsFilter{Query: `engine & "rescue"`, SystemSlug: "test-system", TGID: 42, UnitID: 17, Category: "Fire & EMS", MultiOnly: true, IncludeDead: true, Page: 2}
	srv, err := NewServer(nil, nil, &config.Config{}, "test", slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = srv.pages["recordings.html"].ExecuteTemplate(&out, "layout.html", pageBase{Data: map[string]any{"Filter": f, "Calls": []CallView{}, "Total": 90, "TotalPages": 3}})
	if err != nil {
		t.Fatal(err)
	}
	body := html.UnescapeString(out.String())
	for _, page := range []int{1, 3} {
		link := f.PageURL(page)
		if !strings.Contains(body, `href="`+link+`"`) {
			t.Fatalf("missing page link %s", link)
		}
		u, err := url.Parse(link)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		for key, want := range map[string]string{"q": f.Query, "system": f.SystemSlug, "tg": "42", "unit": "17", "category": f.Category, "multi": "1", "dead": "1"} {
			if q.Get(key) != want {
				t.Errorf("%s: got %q want %q", key, q.Get(key), want)
			}
		}
	}
	for _, field := range []string{`name="tg" value="42"`, `name="unit" value="17"`, `name="category" value="Fire & EMS"`} {
		if !strings.Contains(body, field) {
			t.Errorf("missing form scope: %s", field)
		}
	}
	if strings.Contains(body, `name="page"`) {
		t.Error("filter submission must reset pagination")
	}
}
