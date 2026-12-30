package worker

import "testing"

func TestNewsEvidence(t *testing.T) {
	messages := []dispatch{{N: 3}, {N: 5}}
	existing := []bulletin{{ID: 8}}
	for _, bad := range []string{
		`{}`, `{"stories":null}`,
		`{"stories":[{"id":9,"headline":"Test","summary":"Text","sources":[3]}]}`,
		`{"stories":[{"id":8,"headline":"Test","summary":"Text","sources":[4]}]}`,
		`{"stories":[{"headline":"Test","summary":"Text","sources":[]}]}`,
	} {
		if _, err := parseStories(bad, messages, existing); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	stories, err := parseStories(`{"stories":[{"id":8,"headline":"Road reopens","summary":"Crews cleared the road.","closed":true,"sources":[5,3,3]}]}`, messages, existing)
	if err != nil || len(stories) != 1 || !stories[0].Closed || len(stories[0].Sources) != 2 {
		t.Fatalf("%v %v", stories, err)
	}
	if stories, err = parseStories(`{"stories":[]}`, messages, existing); err != nil || len(stories) != 0 {
		t.Fatal("routine traffic must be skippable")
	}
}

func TestNewsKeepsSupportedProposals(t *testing.T) {
	stories, err := parseStories(`{"stories":[{"id":1,"headline":"Unknown","summary":"Bad link","sources":[1]},{"id":0,"headline":"Bridge closed","summary":"Traffic diverted.","sources":[7]}]}`, []dispatch{{N: 7}}, nil)
	if err != errRejectedStory || len(stories) != 1 || stories[0].Headline != "Bridge closed" {
		t.Fatalf("%v %v", stories, err)
	}
}
