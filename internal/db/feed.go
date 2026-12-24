package db

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// FeedNotifyChannel is the PostgreSQL LISTEN/NOTIFY wake hint channel for SSE fan-out.
const FeedNotifyChannel = "squelchbeat_feed"

const feedPublishAdvisoryLockID int64 = 0x5351424645454401 // "SQBFEED\x01"

// FeedChange represents a single row to publish into feed_changes.
type FeedChange struct {
	SystemID    *int64
	TalkgroupID *int64
	CallID      *uuid.UUID
	CollectorID *string
	EntityType  string
	EntityID    string
	Operation   string // "upsert", "remove", "refresh"
}

// PublishFeedChanges acquires the transaction-scoped feed advisory lock (held through commit)
// so feed_changes IDs are strictly commit-ordered, and inserts all changes.
// Call this LAST in a transaction before Commit, per DATABASE.md lock-ordering rules.
func PublishFeedChanges(ctx context.Context, tx pgx.Tx, changes ...FeedChange) error {
	if len(changes) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", feedPublishAdvisoryLockID); err != nil {
		return err
	}
	for _, ch := range changes {
		if _, err := tx.Exec(ctx, `
			INSERT INTO feed_changes (system_id, talkgroup_id, call_id, collector_id, entity_type, entity_id, operation)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
		`, ch.SystemID, ch.TalkgroupID, ch.CallID, ch.CollectorID, ch.EntityType, ch.EntityID, ch.Operation); err != nil {
			return err
		}
	}
	return nil
}

// NotifyFeedWake sends a best-effort PostgreSQL NOTIFY wake hint after commit.
func NotifyFeedWake(ctx context.Context, pool *pgxpool.Pool) {
	_, _ = pool.Exec(ctx, "SELECT pg_notify($1, '1')", FeedNotifyChannel)
}
