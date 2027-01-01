package worker

import (
	"github.com/UnitVectorY-Labs/squelchbeat/internal/config"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNewsEvidence(t *testing.T) {
	messages := []dispatch{{N: 3}, {N: 5}}
	existing := []bulletin{{ID: 8}}
	for _, bad := range []string{
		`{}`, `{"stories":null}`,
		`{"stories":[{"id":9,"severity":"Moderate","category":"Traffic","headline":"Test","summary":"Text","sources":[3]}]}`,
		`{"stories":[{"id":8,"severity":"Moderate","category":"Traffic","headline":"Test","summary":"Text","sources":[4]}]}`,
		`{"stories":[{"severity":"Moderate","category":"Traffic","headline":"Test","summary":"Text","sources":[]}]}`,
	} {
		if _, err := parseStories(bad, messages, existing); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	stories, err := parseStories(`{"stories":[{"id":8,"severity":"Moderate","category":"Traffic","headline":"Road reopens","summary":"Crews cleared the road.","closed":true,"sources":[5,3,3]}]}`, messages, existing)
	if err != nil || len(stories) != 1 || !stories[0].Closed || len(stories[0].Sources) != 2 {
		t.Fatalf("%v %v", stories, err)
	}
	if stories, err = parseStories(`{"stories":[]}`, messages, existing); err != nil || len(stories) != 0 {
		t.Fatal("routine traffic must be skippable")
	}
}

func TestNewsKeepsSupportedProposals(t *testing.T) {
	stories, err := parseStories(`{"stories":[{"id":1,"severity":"Moderate","category":"Traffic","headline":"Unknown","summary":"Bad link","sources":[1]},{"id":0,"severity":"Moderate","category":"Traffic","headline":"Bridge closed","summary":"Traffic diverted.","sources":[7]}]}`, []dispatch{{N: 7}}, nil)
	if err != errRejectedStory || len(stories) != 1 || stories[0].Headline != "Bridge closed" {
		t.Fatalf("%v %v", stories, err)
	}
}

func TestDeferIncompleteNewsWindow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "timeout") {
			w.WriteHeader(503)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"{\"stories\":[]}"}}]}`)
	}))
	defer srv.Close()
	worker := Worker{cfg: &config.Config{NewsURL: srv.URL}, logger: slog.Default()}
	msgs := make([]dispatch, newsWindow+1)
	for i := range msgs {
		msgs[i] = dispatch{N: i + 1, turn: int64(i + 1)}
	}
	msgs[0].Text = "timeout"
	_, done, err := worker.curate(t.Context(), msgs, nil)
	if err != nil || len(done) != 1 || done[0] != newsWindow+1 {
		t.Fatalf("done=%v err=%v", done, err)
	}
}

func TestNewsStructuredOutput(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		for _, want := range []string{`\"earlier_summaries\":[\"Original\",\"Follow-up\"]`, `"type":"json_schema"`, `"strict":true`, `"additionalProperties":false`, `"enum":[0,8]`, `"enum":[3,11]`, `"reasoning_effort":"medium"`} {
			if !strings.Contains(string(body), want) {
				t.Errorf("missing %s", want)
			}
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"{\"stories\":[]}"}}]}`)
	}))
	defer srv.Close()
	worker := Worker{cfg: &config.Config{NewsURL: srv.URL, NewsReasoningEffort: "medium"}, logger: slog.Default()}
	_, err := worker.edit(t.Context(), []dispatch{{N: 3}, {N: 11}}, []bulletin{{ID: 8, Earlier: []string{"Original", "Follow-up"}}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCategoryAdmission(t *testing.T) {
	active := []string{"Traffic"}
	for _, name := range []string{"Fire", "Weather", "Utilities", "Rescue", "Crime", "Flooding", "Transit", "Hazards", "Facilities"} {
		admitCategory(&active, name)
	}
	if len(active) != 10 || admitCategory(&active, " traffic ") != "Traffic" || admitCategory(&active, "New") != "Other" {
		t.Fatal(active)
	}
	active = active[1:]
	if admitCategory(&active, "Road 23") != "Other" || admitCategory(&active, "Public safety") != "Public safety" {
		t.Fatal(active)
	}
}

func TestReservedMedical(t *testing.T) {
	active := make([]string, 10)
	if admitCategory(&active, "medical") != "Medical" || len(active) != 10 {
		t.Fatal(active)
	}
}
