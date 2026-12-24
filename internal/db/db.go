package db

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// ExpectedSchemaVersion is the minimum schema version required by this binary.
const ExpectedSchemaVersion = 1

const migrationAdvisoryLockID int64 = 0x5351424D49470001 // "SQBMIG\x00\x01"

// Open creates a pgxpool.Pool and verifies connectivity.
func Open(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	if strings.TrimSpace(databaseURL) == "" {
		return nil, errors.New("SQUELCHBEAT_DATABASE_URL is required")
	}
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	cfg.MaxConnLifetime = 30 * time.Minute
	cfg.MaxConnIdleTime = 5 * time.Minute
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect database: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return pool, nil
}

// Migrate applies all pending embedded SQL migrations under an advisory lock.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration connection: %w", err)
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", migrationAdvisoryLockID); err != nil {
		return fmt.Errorf("acquire migration advisory lock: %w", err)
	}
	defer func() {
		_, _ = conn.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", migrationAdvisoryLockID)
	}()

	if _, err := conn.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)
	`); err != nil {
		return fmt.Errorf("ensure schema_migrations: %w", err)
	}

	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		return fmt.Errorf("read embedded migrations: %w", err)
	}
	type migrationFile struct {
		version int
		name    string
		path    string
	}
	var files []migrationFile
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		parts := strings.SplitN(e.Name(), "_", 2)
		ver, err := strconv.Atoi(parts[0])
		if err != nil {
			return fmt.Errorf("invalid migration filename %q: %w", e.Name(), err)
		}
		files = append(files, migrationFile{
			version: ver,
			name:    e.Name(),
			path:    "migrations/" + e.Name(),
		})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].version < files[j].version })

	for _, mf := range files {
		var exists bool
		err := conn.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version = $1)", mf.version).Scan(&exists)
		if err != nil {
			return fmt.Errorf("check migration %d: %w", mf.version, err)
		}
		if exists {
			continue
		}

		sqlBytes, err := migrationsFS.ReadFile(mf.path)
		if err != nil {
			return fmt.Errorf("read migration %s: %w", mf.name, err)
		}

		tx, err := conn.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin migration %s: %w", mf.name, err)
		}
		if _, err := tx.Exec(ctx, string(sqlBytes)); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("execute migration %s: %w", mf.name, err)
		}
		if _, err := tx.Exec(ctx, "INSERT INTO schema_migrations (version, name) VALUES ($1, $2)", mf.version, mf.name); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("record migration %s: %w", mf.name, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit migration %s: %w", mf.name, err)
		}
	}
	return nil
}

// CheckSchemaVersion verifies the database has been migrated to at least ExpectedSchemaVersion.
func CheckSchemaVersion(ctx context.Context, pool *pgxpool.Pool) error {
	var ver int
	err := pool.QueryRow(ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&ver)
	if err != nil {
		return fmt.Errorf("check schema version (run 'squelchbeat migrate' first): %w", err)
	}
	if ver < ExpectedSchemaVersion {
		return fmt.Errorf("schema version %d is older than required %d (run 'squelchbeat migrate')", ver, ExpectedSchemaVersion)
	}
	return nil
}

// RadioRegistry defines systems, sites, talkgroups, and collectors provisioned by `migrate --registry`.
type RadioRegistry struct {
	Systems    []RegistrySystem    `json:"systems"`
	Collectors []RegistryCollector `json:"collectors"`
}

type RegistrySystem struct {
	Slug        string              `json:"slug"`
	DisplayName string              `json:"display_name"`
	Protocol    string              `json:"protocol"`
	SystemKind  string              `json:"system_kind"`
	STTPrompt   *string             `json:"stt_prompt,omitempty"`
	Metadata    map[string]any      `json:"metadata,omitempty"`
	Sites       []RegistrySite      `json:"sites,omitempty"`
	Talkgroups  []RegistryTalkgroup `json:"talkgroups,omitempty"`
}

type RegistrySite struct {
	Slug               string         `json:"slug"`
	DisplayName        string         `json:"display_name"`
	ControlChannelHz   *int64         `json:"control_channel_hz,omitempty"`
	KnownFrequenciesHz []int64        `json:"known_frequencies_hz,omitempty"`
	Metadata           map[string]any `json:"metadata,omitempty"`
}

type RegistryTalkgroup struct {
	TalkgroupNum int     `json:"talkgroup_num"`
	ChannelKey   string  `json:"channel_key,omitempty"`
	AlphaTag     string  `json:"alpha_tag,omitempty"`
	Description  string  `json:"description,omitempty"`
	Category     string  `json:"category,omitempty"`
	STTPrompt    *string `json:"stt_prompt,omitempty"`
}

type RegistryCollector struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Host          string `json:"host"`
	Device        string `json:"device"`
	CollectorType string `json:"collector_type"`
	Mode          string `json:"mode"`
}

// ApplyRegistryFile idempotently provisions systems, sites, talkgroups, and collectors from JSON.
// Re-running does not delete absent archive records or overwrite operator labels.
func ApplyRegistryFile(ctx context.Context, pool *pgxpool.Pool, path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read registry file %s: %w", path, err)
	}
	var reg RadioRegistry
	if err := json.Unmarshal(raw, &reg); err != nil {
		return fmt.Errorf("parse registry file %s: %w", path, err)
	}
	return ApplyRegistry(ctx, pool, &reg)
}

// ApplyRegistry idempotently provisions systems, sites, talkgroups, and collectors in one transaction.
func ApplyRegistry(ctx context.Context, pool *pgxpool.Pool, reg *RadioRegistry) error {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	for _, sys := range reg.Systems {
		metaJSON, err := json.Marshal(defaultMap(sys.Metadata))
		if err != nil {
			return fmt.Errorf("marshal metadata for system %q: %w", sys.Slug, err)
		}
		var sysID int64
		err = tx.QueryRow(ctx, `
			INSERT INTO systems (slug, display_name, protocol, system_kind, stt_prompt, metadata)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (slug) DO UPDATE SET
				protocol = EXCLUDED.protocol,
				system_kind = EXCLUDED.system_kind,
				stt_prompt = COALESCE(systems.stt_prompt, EXCLUDED.stt_prompt),
				metadata = systems.metadata || EXCLUDED.metadata,
				updated_at = now()
			RETURNING id
		`, sys.Slug, sys.DisplayName, sys.Protocol, sys.SystemKind, sys.STTPrompt, metaJSON).Scan(&sysID)
		if err != nil {
			return fmt.Errorf("upsert system %q: %w", sys.Slug, err)
		}

		for _, site := range sys.Sites {
			siteMeta, err := json.Marshal(defaultMap(site.Metadata))
			if err != nil {
				return fmt.Errorf("marshal metadata for site %q: %w", site.Slug, err)
			}
			freqs := site.KnownFrequenciesHz
			if freqs == nil {
				freqs = []int64{}
			}
			_, err = tx.Exec(ctx, `
				INSERT INTO sites (system_id, slug, display_name, control_channel_hz, known_frequencies_hz, metadata)
				VALUES ($1, $2, $3, $4, $5, $6)
				ON CONFLICT (system_id, slug) DO UPDATE SET
					control_channel_hz = COALESCE(EXCLUDED.control_channel_hz, sites.control_channel_hz),
					known_frequencies_hz = CASE WHEN array_length(EXCLUDED.known_frequencies_hz, 1) > 0 THEN EXCLUDED.known_frequencies_hz ELSE sites.known_frequencies_hz END,
					metadata = sites.metadata || EXCLUDED.metadata,
					updated_at = now()
			`, sysID, site.Slug, site.DisplayName, site.ControlChannelHz, freqs, siteMeta)
			if err != nil {
				return fmt.Errorf("upsert site %q/%q: %w", sys.Slug, site.Slug, err)
			}
		}

		for _, tg := range sys.Talkgroups {
			_, err = tx.Exec(ctx, `
				INSERT INTO talkgroups (system_id, talkgroup_num, channel_key, alpha_tag, description, category, stt_prompt)
				VALUES ($1, $2, $3, $4, $5, $6, $7)
				ON CONFLICT (system_id, channel_key, talkgroup_num) DO UPDATE SET
					alpha_tag = CASE WHEN talkgroups.alpha_tag = '' THEN EXCLUDED.alpha_tag ELSE talkgroups.alpha_tag END,
					description = CASE WHEN talkgroups.description = '' THEN EXCLUDED.description ELSE talkgroups.description END,
					category = CASE WHEN talkgroups.category = '' THEN EXCLUDED.category ELSE talkgroups.category END,
					stt_prompt = COALESCE(talkgroups.stt_prompt, EXCLUDED.stt_prompt),
					updated_at = now()
			`, sysID, tg.TalkgroupNum, tg.ChannelKey, tg.AlphaTag, tg.Description, tg.Category, tg.STTPrompt)
			if err != nil {
				return fmt.Errorf("upsert talkgroup %q/%d: %w", sys.Slug, tg.TalkgroupNum, err)
			}
		}
	}

	for _, col := range reg.Collectors {
		_, err := tx.Exec(ctx, `
			INSERT INTO collectors (id, name, host, device, collector_type, mode)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (id) DO UPDATE SET
				name = CASE WHEN collectors.name = '' THEN EXCLUDED.name ELSE collectors.name END,
				host = EXCLUDED.host,
				device = EXCLUDED.device,
				collector_type = EXCLUDED.collector_type,
				mode = EXCLUDED.mode,
				updated_at = now()
		`, col.ID, col.Name, col.Host, col.Device, col.CollectorType, col.Mode)
		if err != nil {
			return fmt.Errorf("upsert collector %q: %w", col.ID, err)
		}
	}

	return tx.Commit(ctx)
}

func defaultMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}
