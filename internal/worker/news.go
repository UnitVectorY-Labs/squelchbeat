package worker

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

//go:embed news.txt
var newsPrompt string

type bulletin struct {
	ID       int64  `json:"id"`
	Headline string `json:"headline"`
	Summary  string `json:"summary"`
	Closed   bool   `json:"closed"`
	Sources  []int  `json:"sources,omitempty"`
	Seen     string `json:"last_seen,omitempty"`
}
type dispatch struct {
	N       int    `json:"n"`
	Channel int64  `json:"channel"`
	Time    string `json:"time"`
	Text    string `json:"text"`
	turn    int64
}

func (w *Worker) newsEnabled() bool { return w.cfg.NewsURL != "" && w.cfg.NewsModel != "" }
func (w *Worker) runNews(ctx context.Context) {
	interval := time.Duration(w.cfg.NewsIntervalSec) * time.Second
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := w.newsCycle(ctx); err != nil {
			w.logger.Error("news cycle failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (w *Worker) edit(ctx context.Context, messages []dispatch, existing []bulletin) ([]bulletin, error) {
	input, err := json.Marshal(map[string]any{"messages": messages, "existing": existing})
	if err != nil {
		return nil, err
	}
	payload := map[string]any{
		"model": w.cfg.NewsModel, "temperature": 0, "max_tokens": 4500,
		"response_format": newsFormat(messages, existing),
		"messages":        []map[string]string{{"role": "system", "content": newsPrompt}, {"role": "user", "content": string(input)}},
	}
	if effort := w.cfg.NewsReasoningEffort; effort != "" {
		payload["reasoning_effort"] = effort
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.cfg.NewsURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if w.cfg.NewsKey != "" {
		req.Header.Set("Authorization", "Bearer "+w.cfg.NewsKey)
	}
	resp, err := (&http.Client{Timeout: 135 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("news provider HTTP %d", resp.StatusCode)
	}
	var reply struct {
		Choices []struct {
			Message struct{ Content string }
			Finish  string `json:"finish_reason"`
		}
	}
	if err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&reply); err != nil {
		return nil, err
	}
	if len(reply.Choices) == 0 || reply.Choices[0].Finish == "length" {
		return nil, errors.New("incomplete news response")
	}
	stories, err := parseStories(reply.Choices[0].Message.Content, messages, existing)
	if errors.Is(err, errRejectedStory) {
		w.logger.Warn("discarded unsupported news proposal", "accepted", len(stories))
		return stories, nil
	}
	return stories, err
}

var errRejectedStory = errors.New("unsupported news proposal")

func parseStories(content string, messages []dispatch, existing []bulletin) ([]bulletin, error) {
	var result struct{ Stories []bulletin }
	if json.Unmarshal([]byte(content), &result) != nil || result.Stories == nil {
		return nil, errors.New("invalid news JSON")
	}
	allowed := map[int64]bool{}
	for _, b := range existing {
		allowed[b.ID] = true
	}
	valid := map[int]bool{}
	for _, m := range messages {
		valid[m.N] = true
	}
	var accepted []bulletin
	var rejected error
	for _, b := range result.Stories {
		if b.ID != 0 && !allowed[b.ID] || strings.TrimSpace(b.Headline) == "" || strings.TrimSpace(b.Summary) == "" || len([]rune(b.Headline)) > 180 || len([]rune(b.Summary)) > 750 || len(b.Sources) == 0 || slices.ContainsFunc(b.Sources, func(n int) bool { return !valid[n] }) {
			rejected = errRejectedStory
			continue
		}
		delete(allowed, b.ID)
		slices.Sort(b.Sources)
		b.Sources = slices.Compact(b.Sources)
		accepted = append(accepted, b)
	}
	return accepted, rejected
}

// Normal traffic takes one request. For bursts, screen parallel windows,
// then edit only the selected evidence together to reconcile shared incidents.
const newsWindow = 48

func (w *Worker) curate(ctx context.Context, msg []dispatch, existing []bulletin) ([]bulletin, []int64, error) {
	type window struct {
		batch   []dispatch
		stories []bulletin
		err     error
	}
	var windows []*window
	var wg sync.WaitGroup
	for batch := range slices.Chunk(msg, newsWindow) {
		part := &window{batch: batch}
		windows = append(windows, part)
		wg.Go(func() { part.stories, part.err = w.edit(ctx, part.batch, existing) })
	}
	wg.Wait()
	var done []int64
	var candidates []bulletin
	selected := make([]bool, len(msg)+1)
	contributing := 0
	for _, part := range windows {
		if part.err != nil {
			w.logger.Warn("news window deferred", "error", part.err, "messages", len(part.batch))
			continue
		}
		for _, m := range part.batch {
			done = append(done, m.turn)
		}
		if len(part.stories) > 0 {
			contributing++
		}
		candidates = append(candidates, part.stories...)
		for _, b := range part.stories {
			for _, n := range b.Sources {
				selected[n] = true
			}
		}
	}
	if len(done) == 0 {
		return nil, nil, errors.New("all news windows deferred")
	}
	if contributing < 2 {
		return candidates, done, nil
	}
	var evidence []dispatch
	for _, m := range msg {
		if selected[m.N] {
			evidence = append(evidence, m)
		}
	}
	stories, err := w.edit(ctx, evidence, existing)
	return stories, done, err
}

func (w *Worker) newsCycle(ctx context.Context) error {
	return pgx.BeginFunc(ctx, w.pool, func(tx pgx.Tx) error {
		var locked bool
		if err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(735211402)").Scan(&locked); err != nil || !locked {
			return err
		}
		// Silence ends tracking without claiming an incident was resolved.
		if _, err := tx.Exec(ctx, `WITH stale AS (
 SELECT * FROM news_articles WHERE status='Active' AND last_seen<now()-interval '2 hours'
 ), archived AS (INSERT INTO news_history SELECT id,updated,status,headline,summary FROM stale)
 UPDATE news_articles SET status='Inactive',updated=now() WHERE id IN (SELECT id FROM stale)`); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT t.id,t.talkgroup_id,to_char(t.turn_started_at AT TIME ZONE 'UTC','YYYY-MM-DD HH24:MI:SS'),left(t.transcript,600)
 FROM news_queue q JOIN call_turns t ON t.id=q.turn_id ORDER BY t.turn_started_at,q.turn_id LIMIT $1`, newsWindow*w.cfg.NewsConcurrency)
		if err != nil {
			return err
		}
		var msg []dispatch
		var ids []int64
		for rows.Next() {
			m := dispatch{N: len(msg) + 1}
			if err := rows.Scan(&m.turn, &m.Channel, &m.Time, &m.Text); err != nil {
				rows.Close()
				return err
			}
			msg = append(msg, m)
			ids = append(ids, m.turn)
		}
		if rows.Err() != nil || len(msg) == 0 {
			return rows.Err()
		}
		rows, err = tx.Query(ctx, `SELECT id,headline,summary,status='Closed',to_char(last_seen AT TIME ZONE 'UTC','YYYY-MM-DD HH24:MI:SS') FROM news_articles WHERE last_seen>now()-interval '4 hours' ORDER BY last_seen DESC LIMIT 24`)
		if err != nil {
			return err
		}
		existing := []bulletin{}
		for rows.Next() {
			var b bulletin
			if err := rows.Scan(&b.ID, &b.Headline, &b.Summary, &b.Closed, &b.Seen); err != nil {
				rows.Close()
				return err
			}
			existing = append(existing, b)
		}
		if rows.Err() != nil {
			return rows.Err()
		}
		stories, done, err := w.curate(ctx, msg, existing)
		if err != nil {
			return err
		}
		for _, b := range stories {
			if err := publish(ctx, tx, b, ids); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, "DELETE FROM news_queue WHERE turn_id=ANY($1)", done)
		if err == nil {
			w.logger.Info("news batch", "messages", len(done), "stories", len(stories))
		}
		return err
	})
}

func publish(ctx context.Context, tx pgx.Tx, b bulletin, ids []int64) error {
	status := "Active"
	if b.Closed {
		status = "Closed"
	}
	if b.ID == 0 {
		if err := tx.QueryRow(ctx, "INSERT INTO news_articles(headline,summary,status) VALUES($1,$2,$3) RETURNING id", b.Headline, b.Summary, status).Scan(&b.ID); err != nil {
			return err
		}
	} else {
		_, err := tx.Exec(ctx, `WITH old AS (
 INSERT INTO news_history SELECT id,updated,status,headline,summary FROM news_articles
 WHERE id=$1 AND (headline,summary,status) IS DISTINCT FROM ($2,$3,$4) RETURNING article_id)
 UPDATE news_articles SET headline=$2,summary=$3,status=$4,last_seen=now(),
 updated=CASE WHEN EXISTS(SELECT FROM old) THEN clock_timestamp() ELSE updated END WHERE id=$1`, b.ID, b.Headline, b.Summary, status)
		if err != nil {
			return err
		}
	}
	for _, n := range b.Sources {
		if _, err := tx.Exec(ctx, "INSERT INTO news_sources VALUES($1,$2) ON CONFLICT DO NOTHING", b.ID, ids[n-1]); err != nil {
			return err
		}
	}
	return nil
}

// Constrain references to the exact evidence and stories supplied in this call.
func newsFormat(messages []dispatch, existing []bulletin) map[string]any {
	ids := []int64{0}
	for _, b := range existing {
		ids = append(ids, b.ID)
	}
	sources := make([]int, len(messages))
	for i, m := range messages {
		sources[i] = m.N
	}
	story := map[string]any{
		"type": "object", "additionalProperties": false,
		"required": []string{"id", "headline", "summary", "closed", "sources"},
		"properties": map[string]any{
			"id":       map[string]any{"type": "integer", "enum": ids},
			"headline": map[string]any{"type": "string", "minLength": 1, "maxLength": 180},
			"summary":  map[string]any{"type": "string", "minLength": 1, "maxLength": 750},
			"closed":   map[string]string{"type": "boolean"},
			"sources":  map[string]any{"type": "array", "minItems": 1, "items": map[string]any{"type": "integer", "enum": sources}},
		},
	}
	schema := map[string]any{
		"type": "object", "additionalProperties": false, "required": []string{"stories"},
		"properties": map[string]any{"stories": map[string]any{"type": "array", "items": story}},
	}
	return map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "news", "strict": true, "schema": schema}}
}
