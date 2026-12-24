package web

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/UnitVectorY-Labs/squelchbeat/internal/db"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	sseClientBufferSize = 64
	sseKeepaliveEvery   = 15 * time.Second
)

type sseMessage struct {
	ID    int64
	Event string
	Data  []byte
}

type sseSubscriber struct {
	talkgroupID int64 // 0 = global / all
	systemID    int64 // 0 = all
	ch          chan sseMessage
	slowReset   chan struct{}
}

// FeedDispatcher runs one PostgreSQL LISTEN + 1s catch-up loop per web replica
// and fans out commit-ordered feed_changes to connected browser SSE clients.
type FeedDispatcher struct {
	pool   *pgxpool.Pool
	logger *slog.Logger

	mu         sync.RWMutex
	subs       map[*sseSubscriber]struct{}
	lastCursor int64
}

func NewFeedDispatcher(pool *pgxpool.Pool, logger *slog.Logger) *FeedDispatcher {
	return &FeedDispatcher{
		pool:   pool,
		logger: logger,
		subs:   make(map[*sseSubscriber]struct{}),
	}
}

func (d *FeedDispatcher) Run(ctx context.Context) {
	// Initialize cursor at current max feed_changes.id.
	_ = d.pool.QueryRow(ctx, "SELECT COALESCE(MAX(id), 0) FROM feed_changes").Scan(&d.lastCursor)

	wakeCh := make(chan struct{}, 1)
	go d.listenLoop(ctx, wakeCh)

	catchup := time.NewTicker(1 * time.Second)
	defer catchup.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-wakeCh:
			// Coalesce bursts for up to 100 ms.
			time.Sleep(80 * time.Millisecond)
			d.drainBatch(ctx)
		case <-catchup.C:
			d.drainBatch(ctx)
		}
	}
}

func (d *FeedDispatcher) listenLoop(ctx context.Context, wakeCh chan<- struct{}) {
	for {
		if ctx.Err() != nil {
			return
		}
		conn, err := d.pool.Acquire(ctx)
		if err != nil {
			time.Sleep(2 * time.Second)
			continue
		}
		if _, err := conn.Exec(ctx, "LISTEN "+db.FeedNotifyChannel); err != nil {
			conn.Release()
			time.Sleep(2 * time.Second)
			continue
		}
		for {
			_, err := conn.Conn().WaitForNotification(ctx)
			if err != nil {
				conn.Release()
				break
			}
			select {
			case wakeCh <- struct{}{}:
			default:
			}
		}
	}
}

type feedRow struct {
	ID          int64
	SystemID    *int64
	TalkgroupID *int64
	CallID      *uuid.UUID
	CollectorID *string
	EntityType  string
	EntityID    string
	Operation   string
}

func (d *FeedDispatcher) drainBatch(ctx context.Context) {
	d.mu.RLock()
	hasSubs := len(d.subs) > 0
	cursor := d.lastCursor
	d.mu.RUnlock()

	if !hasSubs {
		_ = d.pool.QueryRow(ctx, "SELECT COALESCE(MAX(id), 0) FROM feed_changes").Scan(&cursor)
		d.mu.Lock()
		if cursor > d.lastCursor {
			d.lastCursor = cursor
		}
		d.mu.Unlock()
		return
	}

	rows, err := d.pool.Query(ctx, `
		SELECT id, system_id, talkgroup_id, call_id, collector_id, entity_type, entity_id, operation
		FROM feed_changes
		WHERE id > $1
		ORDER BY id ASC
		LIMIT 200
	`, cursor)
	if err != nil {
		return
	}
	var batch []feedRow
	for rows.Next() {
		var r feedRow
		if err := rows.Scan(&r.ID, &r.SystemID, &r.TalkgroupID, &r.CallID, &r.CollectorID, &r.EntityType, &r.EntityID, &r.Operation); err == nil {
			batch = append(batch, r)
		}
	}
	rows.Close()
	if len(batch) == 0 {
		return
	}

	d.mu.Lock()
	d.lastCursor = batch[len(batch)-1].ID
	subs := make([]*sseSubscriber, 0, len(d.subs))
	for s := range d.subs {
		subs = append(subs, s)
	}
	d.mu.Unlock()

	for _, r := range batch {
		payload := map[string]any{
			"id":          r.ID,
			"entity_type": r.EntityType,
			"entity_id":   r.EntityID,
			"operation":   r.Operation,
		}
		if r.SystemID != nil {
			payload["system_id"] = *r.SystemID
		}
		if r.TalkgroupID != nil {
			payload["talkgroup_id"] = *r.TalkgroupID
		}
		if r.CallID != nil {
			payload["call_id"] = r.CallID.String()
		}
		if r.CollectorID != nil {
			payload["collector_id"] = *r.CollectorID
		}
		data, _ := json.Marshal(payload)
		msg := sseMessage{ID: r.ID, Event: "change", Data: data}

		for _, sub := range subs {
			if sub.talkgroupID > 0 && r.TalkgroupID != nil && *r.TalkgroupID != sub.talkgroupID {
				continue
			}
			if sub.systemID > 0 && r.SystemID != nil && *r.SystemID != sub.systemID {
				continue
			}
			select {
			case sub.ch <- msg:
			default:
				// Bounded subscriber buffer overflow -> signal slow client reset.
				select {
				case sub.slowReset <- struct{}{}:
				default:
				}
			}
		}
	}
}

func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	tgID, _ := strconv.ParseInt(r.URL.Query().Get("tg_id"), 10, 64)
	sysID, _ := strconv.ParseInt(r.URL.Query().Get("system_id"), 10, 64)

	var sinceID int64
	if lei := r.Header.Get("Last-Event-ID"); lei != "" {
		sinceID, _ = strconv.ParseInt(lei, 10, 64)
	} else if c := r.URL.Query().Get("cursor"); c != "" {
		sinceID, _ = strconv.ParseInt(c, 10, 64)
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	sub := &sseSubscriber{
		talkgroupID: tgID,
		systemID:    sysID,
		ch:          make(chan sseMessage, sseClientBufferSize),
		slowReset:   make(chan struct{}, 1),
	}

	s.dispatcher.mu.Lock()
	s.dispatcher.subs[sub] = struct{}{}
	s.dispatcher.mu.Unlock()
	defer func() {
		s.dispatcher.mu.Lock()
		delete(s.dispatcher.subs, sub)
		s.dispatcher.mu.Unlock()
	}()

	// Check if cursor predates 7-day retention and replay missed changes if needed.
	if sinceID > 0 {
		var minID int64
		_ = s.pool.QueryRow(r.Context(), "SELECT COALESCE(MIN(id), 0) FROM feed_changes").Scan(&minID)
		if minID > 0 && sinceID < minID-1 {
			_, _ = fmt.Fprintf(w, "event: reset\ndata: {\"reason\":\"cursor_expired\"}\n\n")
			flusher.Flush()
		} else {
			rows, err := s.pool.Query(r.Context(), `
				SELECT id, system_id, talkgroup_id, call_id, collector_id, entity_type, entity_id, operation
				FROM feed_changes
				WHERE id > $1
				ORDER BY id ASC
				LIMIT 200
			`, sinceID)
			if err == nil {
				for rows.Next() {
					var fr feedRow
					if err := rows.Scan(&fr.ID, &fr.SystemID, &fr.TalkgroupID, &fr.CallID, &fr.CollectorID, &fr.EntityType, &fr.EntityID, &fr.Operation); err == nil {
						if tgID > 0 && fr.TalkgroupID != nil && *fr.TalkgroupID != tgID {
							continue
						}
						payload := map[string]any{
							"id":          fr.ID,
							"entity_type": fr.EntityType,
							"entity_id":   fr.EntityID,
							"operation":   fr.Operation,
						}
						if fr.TalkgroupID != nil {
							payload["talkgroup_id"] = *fr.TalkgroupID
						}
						if fr.CallID != nil {
							payload["call_id"] = fr.CallID.String()
						}
						b, _ := json.Marshal(payload)
						_, _ = fmt.Fprintf(w, "id: %d\nevent: change\ndata: %s\n\n", fr.ID, b)
					}
				}
				rows.Close()
				flusher.Flush()
			}
		}
	}

	_, _ = fmt.Fprintf(w, ": connected\n\n")
	flusher.Flush()

	keepalive := time.NewTicker(sseKeepaliveEvery)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-sub.slowReset:
			_, _ = fmt.Fprintf(w, "event: reset\ndata: {\"reason\":\"slow_client\"}\n\n")
			flusher.Flush()
			return
		case msg := <-sub.ch:
			_, _ = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", msg.ID, msg.Event, msg.Data)
			flusher.Flush()
		case <-keepalive.C:
			_, _ = fmt.Fprintf(w, ": keepalive\n\n")
			flusher.Flush()
		}
	}
}
