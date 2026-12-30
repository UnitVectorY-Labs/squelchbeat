package web

import (
	"bytes"
	"github.com/UnitVectorY-Labs/squelchbeat/internal/config"
	"log/slog"
	"strings"
	"testing"
)

func TestNewsFeed(t *testing.T) {
	s, err := NewServer(nil, nil, &config.Config{}, "test", slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	source := newsSource{Turn: 42, Group: 9, Name: "Dispatch", Transcript: "<script>unsafe</script>"}
	data := newsPage{Articles: []article{{revision: revision{Headline: "Bridge open"}, History: []revision{{Headline: "Bridge closed"}}, Sources: []newsSource{source}, Groups: []newsSource{source}}}}
	err = s.pages["news.html"].ExecuteTemplate(&out, "layout.html", pageBase{NavSection: "news", IsStandaloneLayout: true, Data: data})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`href="/news" aria-current="page"`, "Bridge open", "Previous versions (1)", "Bridge closed", "/audio/turns/42", "/chat/tg/9", "&lt;script&gt;"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q", want)
		}
	}
}
