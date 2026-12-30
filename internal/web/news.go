package web

import (
	"fmt"
	"github.com/jackc/pgx/v5"
	"net/http"
	"strconv"
	"time"
)

type revision struct {
	Updated                   time.Time
	Headline, Summary, Status string
}
type newsSource struct {
	Turn, Group                       int64
	Number                            int
	System, Channel, Name, Transcript string
	Recorded                          time.Time
}
type article struct {
	ID     int64
	Posted time.Time
	revision
	History         []revision
	Sources, Groups []newsSource
}
type newsPage struct {
	Articles       []article
	Next, Previous int
}

func (s *Server) handleNews(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = max(1, min(page, 1000000))
	feed, err := s.loadNews(r, page)
	if err != nil {
		s.logger.Error("load news", "error", err)
		http.Error(w, "News unavailable", 500)
		return
	}
	s.render(w, r, "news.html", pageBase{Title: "News — Squelchbeat", NavSection: "news", IsStandaloneLayout: true, Data: feed})
}

func (s *Server) loadNews(r *http.Request, page int) (newsPage, error) {
	ctx := r.Context()
	feed := newsPage{Previous: page - 1}
	rows, err := s.pool.Query(ctx, `SELECT id,posted,updated,headline,summary,status FROM news_articles ORDER BY updated DESC,id DESC LIMIT 21 OFFSET $1`, (page-1)*20)
	if err != nil {
		return feed, err
	}
	articles, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (article, error) {
		var a article
		err := row.Scan(&a.ID, &a.Posted, &a.Updated, &a.Headline, &a.Summary, &a.Status)
		return a, err
	})
	if err != nil {
		return feed, err
	}
	if len(articles) > 20 {
		feed.Next = page + 1
		articles = articles[:20]
	}
	feed.Articles = articles
	var ids []int64
	index := map[int64]*article{}
	for i := range articles {
		ids = append(ids, articles[i].ID)
		index[articles[i].ID] = &articles[i]
	}
	if len(ids) == 0 {
		return feed, nil
	}
	rows, err = s.pool.Query(ctx, `SELECT article_id,updated,headline,summary,status FROM news_history WHERE article_id=ANY($1) ORDER BY updated DESC`, ids)
	if err != nil {
		return feed, err
	}
	var id int64
	var v revision
	_, err = pgx.ForEachRow(rows, []any{&id, &v.Updated, &v.Headline, &v.Summary, &v.Status}, func() error {
		index[id].History = append(index[id].History, v)
		return nil
	})
	if err != nil {
		return feed, err
	}
	rows, err = s.pool.Query(ctx, `SELECT n.article_id,t.id,g.id,g.talkgroup_num,s.slug,g.channel_key,g.alpha_tag,t.transcript,t.turn_started_at
 FROM news_sources n JOIN call_turns t ON t.id=n.turn_id JOIN talkgroups g ON g.id=t.talkgroup_id
 JOIN systems s ON s.id=g.system_id WHERE n.article_id=ANY($1) ORDER BY t.turn_started_at,t.id`, ids)
	if err != nil {
		return feed, err
	}
	seen := map[[2]int64]bool{}
	var x newsSource
	_, err = pgx.ForEachRow(rows, []any{&id, &x.Turn, &x.Group, &x.Number, &x.System, &x.Channel, &x.Name, &x.Transcript, &x.Recorded}, func() error {
		if m, ok := s.talkgroups.Lookup(x.System, x.Number, x.Channel); ok && m.Name != "" {
			x.Name = m.Name
		}
		if x.Name == "" {
			x.Name = fmt.Sprintf("%s · TG %d", x.System, x.Number)
		}
		a := index[id]
		a.Sources = append(a.Sources, x)
		key := [2]int64{id, x.Group}
		if !seen[key] {
			a.Groups = append(a.Groups, x)
			seen[key] = true
		}
		return nil
	})
	return feed, err
}
