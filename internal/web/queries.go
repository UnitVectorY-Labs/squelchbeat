package web

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type SystemSummary struct {
	ID          int64
	Slug        string
	DisplayName string
	Protocol    string
	SystemKind  string
	Active      bool
	CallCount   int64
}

type OverviewStats struct {
	TotalCalls       int64
	PlayableCalls    int64
	DeadAirCalls     int64
	TranscribedCalls int64
	PendingAudio     int64
	PendingSTT       int64
	DeadJobs         int64
	EncryptedEvents  int64
	OnlineCollectors int64
	TotalCollectors  int64
	ActiveTalkgroups int64
	TotalSpeakers    int64
	STTPausedReason  string
}

type CollectorView struct {
	Load                             []loadBin
	Capacity, Scale, Peak, HourCalls int
	ID                               string
	Name                             string
	Host                             string
	Device                           string
	CollectorType                    string
	Mode                             string
	CenterHz                         int64
	SampleRateHz                     int64
	MinHz                            int64
	MaxHz                            int64
	ProfileName                      string
	Status                           string
	LiveStatus                       string // online / degraded / offline (25s heartbeat TTL)
	LastHeartbeatAt                  *time.Time
	OutboxMetrics                    map[string]any
	Systems                          []CollectorSystemView
}

type CollectorSystemView struct {
	SystemID    int64
	SystemSlug  string
	DisplayName string
	Channels    []CollectorSiteChannels
	KnownFreqs  []FreqBandStatus
	InBandCount int
	TotalCount  int
}

type FreqBandStatus struct {
	FreqHz int64
	Role   string // "control" or "voice"
	InBand bool
	HasSDR bool
}

type CollectorSiteChannels struct {
	SiteSlug string `json:"site_slug"`
	Channels []struct {
		FreqHz int64  `json:"freq_hz"`
		Role   string `json:"role"`
		State  string `json:"state"`
	} `json:"channels"`
}

type TalkgroupView struct {
	ID                  int64
	SystemID            int64
	SystemSlug          string
	SystemName          string
	TalkgroupNum        int
	ChannelKey          string
	AlphaTag            string
	Description         string
	Group               string
	Category            string
	CryptoClass         string
	ClearCallCount      int64
	EncryptedEventCount int64
	LastCallAt          *time.Time
	LastChatAt          *time.Time
	RecentCount         int64
}

func (t TalkgroupView) DisplayTitle() string {
	if t.AlphaTag != "" {
		return t.AlphaTag
	}
	if t.ChannelKey != "" {
		return t.ChannelKey
	}
	return fmt.Sprintf("TG %d", t.TalkgroupNum)
}

func (t TalkgroupView) EffectiveGroup() string {
	if t.Group != "" {
		return t.Group
	}
	return t.Category
}

type SpeakerView struct {
	ID             int64
	SystemID       int64
	SystemSlug     string
	SystemName     string
	IdentityKind   string
	IdentityValue  string
	Alias          string
	AliasSource    string
	FirstSeenAt    time.Time
	LastSeenAt     time.Time
	TurnCount      int64
	AirtimeMs      int64
	TalkgroupCount int64
}

func (u SpeakerView) DisplayName() string {
	if u.Alias != "" {
		return u.Alias
	}
	return u.IdentityValue
}

type CallTurnView struct {
	ID                int64     `json:"id"`
	CallID            string    `json:"call_id"`
	TurnIdx           int       `json:"turn_idx"`
	TurnStartedAt     time.Time `json:"turn_started_at"`
	UnitID            *int64    `json:"unit_id,omitempty"`
	SpeakerIdentity   string    `json:"speaker_identity"`
	SpeakerLabel      string    `json:"speaker_label"`
	StartMs           int       `json:"start_ms"`
	EndMs             int       `json:"end_ms"`
	RawDurationMs     int       `json:"raw_duration_ms"`
	CroppedDurationMs int       `json:"cropped_duration_ms"`
	IsDeadAir         bool      `json:"is_dead_air"`
	STTStatus         string    `json:"stt_status"`
	STTModel          string    `json:"stt_model"`
	STTMs             int       `json:"stt_ms"`
	Transcript        string    `json:"transcript"`
	AudioURL          string    `json:"audio_url"`
}

type CallView struct {
	ID                string         `json:"id"`
	SystemID          int64          `json:"system_id"`
	SystemSlug        string         `json:"system_slug"`
	SystemName        string         `json:"system_name"`
	TalkgroupID       int64          `json:"talkgroup_id"`
	TalkgroupNum      int            `json:"talkgroup_num"`
	TalkgroupLabel    string         `json:"talkgroup_label"`
	Group             string         `json:"group,omitempty"`
	Category          string         `json:"category"`
	CollectorID       string         `json:"collector_id"`
	Protocol          string         `json:"protocol"`
	StartedAt         time.Time      `json:"started_at"`
	EndedAt           time.Time      `json:"ended_at"`
	FreqHz            int64          `json:"freq_hz"`
	Emergency         bool           `json:"emergency"`
	RawDurationMs     int            `json:"raw_duration_ms"`
	CroppedDurationMs int            `json:"cropped_duration_ms"`
	DeadAirRemovedMs  int            `json:"dead_air_removed_ms"`
	SpeechSegments    int            `json:"speech_segments"`
	RmsDB             float64        `json:"rms_db"`
	PeakDB            float64        `json:"peak_db"`
	IsDeadAir         bool           `json:"is_dead_air"`
	TurnCount         int            `json:"turn_count"`
	AudioStatus       string         `json:"audio_status"`
	STTStatus         string         `json:"stt_status"`
	STTModel          string         `json:"stt_model"`
	STTMs             int            `json:"stt_ms"`
	Transcript        string         `json:"transcript"`
	HasRawAudio       bool           `json:"has_raw_audio"`
	HasCroppedAudio   bool           `json:"has_cropped_audio"`
	Turns             []CallTurnView `json:"turns,omitempty"`
}

func (c CallView) EffectiveGroup() string {
	if c.Group != "" {
		return c.Group
	}
	return c.Category
}

type ActivityEventView struct {
	ID                int64
	SystemID          int64
	SystemSlug        string
	SystemName        string
	TalkgroupID       int64
	TalkgroupNum      int
	TalkgroupLabel    string
	Group             string
	UnitID            *int64
	SpeakerLabel      string
	CallID            *string
	CollectorID       string
	Protocol          string
	OccurredAt        time.Time
	FreqHz            int64
	InWindow          bool
	ClearObserved     bool
	EncryptedObserved bool
	RecordingExpected bool
	CaptureState      string
	DerivedStatus     string
	EncryptionAlg     string
}

// ChatTimelineItem is either a playable turn ("turn") or a missed-transmission gap ("gap").
type ChatTimelineItem struct {
	Kind         string    `json:"kind"` // "turn" or "gap"
	ItemID       int64     `json:"item_id"`
	OccurredAt   time.Time `json:"occurred_at"`
	CallID       string    `json:"call_id,omitempty"`
	TalkgroupID  int64     `json:"talkgroup_id"`
	UnitID       *int64    `json:"unit_id,omitempty"`
	SpeakerID    string    `json:"speaker_id,omitempty"`
	SpeakerLabel string    `json:"speaker_label,omitempty"`
	DurationMs   int       `json:"duration_ms,omitempty"`
	FreqHz       int64     `json:"freq_hz,omitempty"`
	Emergency    bool      `json:"emergency,omitempty"`
	STTStatus    string    `json:"stt_status,omitempty"`
	STTModel     string    `json:"stt_model,omitempty"`
	Transcript   string    `json:"transcript,omitempty"`
	AudioURL     string    `json:"audio_url,omitempty"`
	RawAudioURL  string    `json:"raw_audio_url,omitempty"`
	GapStatus    string    `json:"gap_status,omitempty"`
	Encrypted    bool      `json:"encrypted,omitempty"`
}

type ChatCursor struct {
	OccurredAt time.Time `json:"t"`
	Kind       string    `json:"k"`
	ItemID     int64     `json:"i"`
}

func encodeChatCursor(c ChatCursor) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeChatCursor(s string) (*ChatCursor, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	var c ChatCursor
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

func (s *Server) listSystems(ctx context.Context) ([]SystemSummary, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT s.id, s.slug, s.display_name, s.protocol, s.system_kind,
		       EXISTS (
		           SELECT 1 FROM collector_systems cs
		           JOIN collectors c ON c.id = cs.collector_id
		           WHERE cs.system_id = s.id
		             AND c.status IN ('online', 'degraded')
		             AND c.last_heartbeat_at > now() - interval '25 seconds'
		       ) AS active,
		       (SELECT COUNT(*) FROM calls WHERE system_id = s.id) AS call_count
		FROM systems s
		ORDER BY active DESC, s.display_name ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SystemSummary
	for rows.Next() {
		var sys SystemSummary
		if err := rows.Scan(&sys.ID, &sys.Slug, &sys.DisplayName, &sys.Protocol, &sys.SystemKind, &sys.Active, &sys.CallCount); err != nil {
			return nil, err
		}
		out = append(out, sys)
	}
	return out, nil
}

func (s *Server) loadOverviewStats(ctx context.Context, systemSlug string) (OverviewStats, error) {
	var st OverviewStats
	var sysFilter int64
	if systemSlug != "" {
		_ = s.pool.QueryRow(ctx, "SELECT id FROM systems WHERE slug = $1", systemSlug).Scan(&sysFilter)
	}

	_ = s.pool.QueryRow(ctx, `
		SELECT
			COUNT(*),
			COUNT(*) FILTER (WHERE NOT is_dead_air AND audio_status = 'done'),
			COUNT(*) FILTER (WHERE is_dead_air),
			COUNT(*) FILTER (WHERE stt_status = 'done'),
			COUNT(*) FILTER (WHERE audio_status = 'pending'),
			COUNT(*) FILTER (WHERE stt_status = 'pending' AND NOT is_dead_air)
		FROM calls
		WHERE ($1 = 0 OR system_id = $1)
	`, sysFilter).Scan(&st.TotalCalls, &st.PlayableCalls, &st.DeadAirCalls, &st.TranscribedCalls, &st.PendingAudio, &st.PendingSTT)

	_ = s.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM processing_jobs WHERE status = 'dead' AND abandoned_at IS NULL
	`).Scan(&st.DeadJobs)

	_ = s.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM radio_events WHERE encrypted_observed AND ($1 = 0 OR system_id = $1)
	`, sysFilter).Scan(&st.EncryptedEvents)

	_ = s.pool.QueryRow(ctx, `
		SELECT
			COUNT(*) FILTER (WHERE status IN ('online', 'degraded') AND last_heartbeat_at > now() - interval '25 seconds'),
			COUNT(*)
		FROM collectors WHERE retired_at IS NULL
	`).Scan(&st.OnlineCollectors, &st.TotalCollectors)

	_ = s.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM talkgroups WHERE ($1 = 0 OR system_id = $1) AND (clear_call_count > 0 OR encrypted_event_count > 0)
	`, sysFilter).Scan(&st.ActiveTalkgroups)

	_ = s.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM units WHERE ($1 = 0 OR system_id = $1)
	`, sysFilter).Scan(&st.TotalSpeakers)

	_ = s.pool.QueryRow(ctx, `
		SELECT pause_reason FROM worker_dependencies
		WHERE provider_id = 'stt_default' AND (auth_failed OR (paused_until IS NOT NULL AND paused_until > now()))
	`).Scan(&st.STTPausedReason)

	return st, nil
}

func (s *Server) listCollectors(ctx context.Context) ([]CollectorView, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, name, host, device, collector_type, mode,
		       center_hz, sample_rate_hz, min_hz, max_hz, profile_name,
		       status, last_heartbeat_at, outbox_metrics
		FROM collectors
		WHERE retired_at IS NULL
		ORDER BY (status IN ('online', 'degraded') AND last_heartbeat_at > now() - interval '25 seconds') DESC, id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var cols []CollectorView
	for rows.Next() {
		var c CollectorView
		var outboxRaw []byte
		if err := rows.Scan(
			&c.ID, &c.Name, &c.Host, &c.Device, &c.CollectorType, &c.Mode,
			&c.CenterHz, &c.SampleRateHz, &c.MinHz, &c.MaxHz, &c.ProfileName,
			&c.Status, &c.LastHeartbeatAt, &outboxRaw,
		); err != nil {
			return nil, err
		}
		if len(outboxRaw) > 0 {
			_ = json.Unmarshal(outboxRaw, &c.OutboxMetrics)
		}
		if c.LastHeartbeatAt != nil && time.Since(*c.LastHeartbeatAt) <= 25*time.Second && c.Status != "offline" {
			c.LiveStatus = c.Status
		} else {
			c.LiveStatus = "offline"
		}
		cols = append(cols, c)
	}
	rows.Close()

	for i := range cols {
		sRows, err := s.pool.Query(ctx, `
			SELECT s.id, s.slug, s.display_name, cs.channels,
			       COALESCE(
			         (SELECT array_agg(DISTINCT f ORDER BY f) FROM sites st, unnest(st.known_frequencies_hz) f WHERE st.system_id = s.id),
			         '{}'::bigint[]
			       )
			FROM collector_systems cs
			JOIN systems s ON s.id = cs.system_id
			WHERE cs.collector_id = $1
			ORDER BY s.display_name ASC
		`, cols[i].ID)
		if err != nil {
			continue
		}
		for sRows.Next() {
			var cs CollectorSystemView
			var chRaw []byte
			var knownFreqs []int64
			if err := sRows.Scan(&cs.SystemID, &cs.SystemSlug, &cs.DisplayName, &chRaw, &knownFreqs); err == nil {
				_ = json.Unmarshal(chRaw, &cs.Channels)
				ctrlSet := make(map[int64]bool)
				for _, siteCh := range cs.Channels {
					for _, ch := range siteCh.Channels {
						if ch.Role == "control" {
							ctrlSet[ch.FreqHz] = true
						}
					}
				}
				hasWindow := cols[i].MaxHz > cols[i].MinHz
				for _, f := range knownFreqs {
					role := "voice"
					if ctrlSet[f] {
						role = "control"
					}
					inBand := hasWindow && f >= cols[i].MinHz && f <= cols[i].MaxHz
					if inBand {
						cs.InBandCount++
					}
					cs.TotalCount++
					cs.KnownFreqs = append(cs.KnownFreqs, FreqBandStatus{
						FreqHz: f,
						Role:   role,
						InBand: inBand,
						HasSDR: hasWindow,
					})
				}
				cols[i].Systems = append(cols[i].Systems, cs)
			}
		}
		sRows.Close()
	}
	return cols, nil
}

type CoverageFreqRow struct {
	SystemName, SystemSlug string
	FreqHz                 int64
	TotalGrants            int64
	ClearGrants            int64
	EncGrants              int64
	InWindow               int64
	OutOfWindow            int64
}

type CoverageBucket struct {
	Bucket    time.Time `json:"bucket"`
	Recorded  int64     `json:"recorded"`
	Encrypted int64     `json:"encrypted"`
	OutOfBand int64     `json:"out_of_band"`
	Other     int64     `json:"other"`
}

type SiteFreqSummary struct {
	SystemSlug       string
	SystemName       string
	Protocol         string
	SiteName         string
	Active           bool
	ControlChannelHz *int64
	Freqs            []FreqBandStatus
	InBandCount      int
	TotalCount       int
}

func (s *Server) listConfiguredSiteFreqs(ctx context.Context, systemSlug string) ([]SiteFreqSummary, error) {
	// Load online collector passbands per system_id.
	type band struct{ minHz, maxHz int64 }
	sysBands := make(map[int64][]band)
	bRows, err := s.pool.Query(ctx, `
		SELECT cs.system_id, c.min_hz, c.max_hz
		FROM collector_systems cs
		JOIN collectors c ON c.id = cs.collector_id
		WHERE c.status IN ('online', 'degraded')
		  AND c.last_heartbeat_at > now() - interval '25 seconds'
		  AND c.max_hz > c.min_hz
	`)
	if err == nil {
		for bRows.Next() {
			var sid, lo, hi int64
			if err := bRows.Scan(&sid, &lo, &hi); err == nil {
				sysBands[sid] = append(sysBands[sid], band{lo, hi})
			}
		}
		bRows.Close()
	}

	rows, err := s.pool.Query(ctx, `
		SELECT s.id, s.slug, s.display_name, s.protocol, st.display_name,
		       st.control_channel_hz, st.known_frequencies_hz
		FROM systems s
		JOIN sites st ON st.system_id = s.id
		WHERE ($1 = '' OR s.slug = $1)
		ORDER BY s.display_name ASC, st.display_name ASC
	`, systemSlug)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SiteFreqSummary
	for rows.Next() {
		var sysID int64
		var r SiteFreqSummary
		var rawFreqs []int64
		if err := rows.Scan(&sysID, &r.SystemSlug, &r.SystemName, &r.Protocol, &r.SiteName, &r.ControlChannelHz, &rawFreqs); err == nil {
			bands := sysBands[sysID]
			r.Active = len(bands) > 0
			for _, f := range rawFreqs {
				inBand := false
				for _, b := range bands {
					if f >= b.minHz && f <= b.maxHz {
						inBand = true
						break
					}
				}
				role := "voice"
				if r.ControlChannelHz != nil && *r.ControlChannelHz == f {
					role = "control"
				}
				if inBand {
					r.InBandCount++
				}
				r.TotalCount++
				r.Freqs = append(r.Freqs, FreqBandStatus{
					FreqHz: f,
					Role:   role,
					InBand: inBand,
					HasSDR: r.Active,
				})
			}
			out = append(out, r)
		}
	}
	return out, nil
}

func (s *Server) loadCoverage(ctx context.Context, systemSlug string, window string) ([]CoverageFreqRow, []CoverageBucket, error) {
	interval := "24 hours"
	binSize := "1 hour"
	switch window {
	case "6h":
		interval = "6 hours"
		binSize = "15 minutes"
	case "7d":
		interval = "7 days"
		binSize = "6 hours"
	}

	var sysID int64
	if systemSlug != "" {
		if err := s.pool.QueryRow(ctx, "SELECT id FROM systems WHERE slug = $1", systemSlug).Scan(&sysID); err != nil {
			return nil, nil, err
		}
	}

	fRows, err := s.pool.Query(ctx, `
		WITH combined AS (
			SELECT system_id,freq_hz, true AS is_clear, false AS is_enc, true AS in_win
			FROM calls
			WHERE started_at >= now() - $1::interval AND ($2 = 0 OR system_id = $2)
			UNION ALL
			SELECT system_id,freq_hz, (clear_observed OR call_id IS NOT NULL), encrypted_observed, in_window
			FROM radio_events
			WHERE call_id IS NULL AND occurred_at >= now() - $1::interval AND ($2 = 0 OR system_id = $2)
		)
		SELECT s.display_name,s.slug,freq_hz,
		       COUNT(*),
		       COUNT(*) FILTER (WHERE is_clear),
		       COUNT(*) FILTER (WHERE is_enc),
		       COUNT(*) FILTER (WHERE in_win),
		       COUNT(*) FILTER (WHERE NOT in_win)
		FROM combined JOIN systems s ON s.id=combined.system_id
		GROUP BY s.slug,s.display_name,freq_hz
		ORDER BY COUNT(*) DESC, freq_hz ASC

	`, interval, sysID)
	if err != nil {
		return nil, nil, err
	}
	var freqs []CoverageFreqRow
	for fRows.Next() {
		var r CoverageFreqRow
		if err := fRows.Scan(&r.SystemName, &r.SystemSlug, &r.FreqHz, &r.TotalGrants, &r.ClearGrants, &r.EncGrants, &r.InWindow, &r.OutOfWindow); err == nil {
			freqs = append(freqs, r)
		}
	}
	fRows.Close()

	bRows, err := s.pool.Query(ctx, `
		WITH combined AS (
			SELECT started_at AS ts, true AS is_rec, false AS is_enc, true AS in_win
			FROM calls
			WHERE started_at >= now() - $2::interval AND ($3 = 0 OR system_id = $3)
			UNION ALL
			SELECT occurred_at AS ts, false AS is_rec, encrypted_observed AS is_enc, in_window AS in_win
			FROM radio_events
			WHERE call_id IS NULL AND occurred_at >= now() - $2::interval AND ($3 = 0 OR system_id = $3)
		)
		SELECT b,
		       COUNT(*) FILTER (WHERE is_rec),
		       COUNT(*) FILTER (WHERE NOT is_rec AND is_enc),
		       COUNT(*) FILTER (WHERE NOT is_rec AND NOT is_enc AND NOT in_win),
		       COUNT(*) FILTER (WHERE NOT is_rec AND NOT is_enc AND in_win)
		FROM generate_series(date_bin($1::interval, now()-$2::interval, TIMESTAMPTZ '2020-01-01'),now(),$1::interval) AS bins(b)
 LEFT JOIN combined ON date_bin($1::interval,ts,TIMESTAMPTZ '2020-01-01')=b
 GROUP BY b
		ORDER BY b ASC
	`, binSize, interval, sysID)
	if err != nil {
		return freqs, nil, err
	}
	var buckets []CoverageBucket
	for bRows.Next() {
		var b CoverageBucket
		if err := bRows.Scan(&b.Bucket, &b.Recorded, &b.Encrypted, &b.OutOfBand, &b.Other); err == nil {
			buckets = append(buckets, b)
		}
	}
	bRows.Close()
	return freqs, buckets, nil
}

type RecordingsFilter struct {
	Query       string
	SystemSlug  string
	TGID        int64
	Category    string
	UnitID      int64
	MultiOnly   bool
	IncludeDead bool
	Page        int
	PageSize    int
}

func (s *Server) listRecordings(ctx context.Context, f RecordingsFilter) ([]CallView, int64, error) {
	if f.Page < 1 {
		f.Page = 1
	}
	if f.PageSize <= 0 || f.PageSize > 100 {
		f.PageSize = 30
	}

	var args []any
	var where []string
	arg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	if !f.IncludeDead {
		where = append(where, "NOT c.is_dead_air")
	}
	if f.SystemSlug != "" {
		where = append(where, "s.slug = "+arg(f.SystemSlug))
	}
	if f.TGID > 0 {
		where = append(where, "c.talkgroup_id = "+arg(f.TGID))
	}
	if f.Category != "" {
		where = append(where, "tg.category = "+arg(f.Category))
	}
	if f.UnitID > 0 {
		where = append(where, "EXISTS (SELECT 1 FROM call_turns ct WHERE ct.call_id = c.id AND ct.unit_id = "+arg(f.UnitID)+")")
	}
	if f.MultiOnly {
		where = append(where, "c.turn_count > 1")
	}
	if strings.TrimSpace(f.Query) != "" {
		where = append(where, "c.search_tsv @@ websearch_to_tsquery('english', "+arg(strings.TrimSpace(f.Query))+")")
	}

	whereSQL := ""
	if len(where) > 0 {
		whereSQL = "WHERE " + strings.Join(where, " AND ")
	}

	var total int64
	countSQL := fmt.Sprintf(`
		SELECT COUNT(*)
		FROM calls c
		JOIN systems s ON s.id = c.system_id
		JOIN talkgroups tg ON tg.id = c.talkgroup_id
		%s
	`, whereSQL)
	if err := s.pool.QueryRow(ctx, countSQL, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	limitArg := arg(f.PageSize)
	offsetArg := arg((f.Page - 1) * f.PageSize)
	listSQL := fmt.Sprintf(`
		SELECT c.id, c.system_id, s.slug, s.display_name, c.talkgroup_id, tg.talkgroup_num,
		       COALESCE(NULLIF(tg.alpha_tag, ''), NULLIF(tg.channel_key, ''), 'TG ' || tg.talkgroup_num::text),
		       tg.category, c.collector_id, c.protocol, c.started_at, c.ended_at, c.freq_hz,
		       c.emergency, c.raw_duration_ms, c.cropped_duration_ms, c.dead_air_removed_ms,
		       c.speech_segments, c.rms_db, c.peak_db, c.is_dead_air, c.turn_count,
		       c.audio_status, c.stt_status, c.stt_model, c.stt_ms, c.transcript,
		       EXISTS (SELECT 1 FROM audio_blobs b WHERE b.call_id = c.id AND b.variant = 'raw' AND b.is_current AND b.expired_at IS NULL),
		       EXISTS (SELECT 1 FROM audio_blobs b WHERE b.call_id = c.id AND b.variant = 'cropped' AND b.is_current AND b.expired_at IS NULL)
		FROM calls c
		JOIN systems s ON s.id = c.system_id
		JOIN talkgroups tg ON tg.id = c.talkgroup_id
		%s
		ORDER BY c.started_at DESC, c.id DESC
		LIMIT %s OFFSET %s
	`, whereSQL, limitArg, offsetArg)

	rows, err := s.pool.Query(ctx, listSQL, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var calls []CallView
	var callIDs []uuid.UUID
	callIdx := make(map[string]int)
	for rows.Next() {
		var cv CallView
		var cid uuid.UUID
		if err := rows.Scan(
			&cid, &cv.SystemID, &cv.SystemSlug, &cv.SystemName, &cv.TalkgroupID, &cv.TalkgroupNum,
			&cv.TalkgroupLabel, &cv.Category, &cv.CollectorID, &cv.Protocol, &cv.StartedAt, &cv.EndedAt,
			&cv.FreqHz, &cv.Emergency, &cv.RawDurationMs, &cv.CroppedDurationMs, &cv.DeadAirRemovedMs,
			&cv.SpeechSegments, &cv.RmsDB, &cv.PeakDB, &cv.IsDeadAir, &cv.TurnCount,
			&cv.AudioStatus, &cv.STTStatus, &cv.STTModel, &cv.STTMs, &cv.Transcript,
			&cv.HasRawAudio, &cv.HasCroppedAudio,
		); err != nil {
			return nil, 0, err
		}
		cv.ID = cid.String()
		s.enrichCall(&cv)
		callIdx[cv.ID] = len(calls)
		calls = append(calls, cv)
		callIDs = append(callIDs, cid)
	}
	rows.Close()

	// Batch load turns for all returned calls.
	if len(callIDs) > 0 {
		tRows, err := s.pool.Query(ctx, `
			SELECT t.id, t.call_id, t.turn_idx, t.turn_started_at, t.unit_id,
			       COALESCE(u.identity_value, ''),
			       COALESCE(NULLIF(t.observed_alias, ''), NULLIF(u.alias, ''), u.identity_value, 'Unknown'),
			       t.start_ms, t.end_ms, t.raw_duration_ms, t.cropped_duration_ms,
			       t.is_dead_air, t.stt_status, t.stt_model, t.stt_ms, t.transcript
			FROM call_turns t
			LEFT JOIN units u ON u.id = t.unit_id
			WHERE t.call_id = ANY($1::uuid[])
			ORDER BY t.call_id, t.turn_idx ASC
		`, callIDs)
		if err == nil {
			for tRows.Next() {
				var tv CallTurnView
				var cid uuid.UUID
				if err := tRows.Scan(
					&tv.ID, &cid, &tv.TurnIdx, &tv.TurnStartedAt, &tv.UnitID,
					&tv.SpeakerIdentity, &tv.SpeakerLabel,
					&tv.StartMs, &tv.EndMs, &tv.RawDurationMs, &tv.CroppedDurationMs,
					&tv.IsDeadAir, &tv.STTStatus, &tv.STTModel, &tv.STTMs, &tv.Transcript,
				); err == nil {
					tv.CallID = cid.String()
					tv.AudioURL = fmt.Sprintf("/audio/turns/%d", tv.ID)
					if idx, ok := callIdx[tv.CallID]; ok {
						calls[idx].Turns = append(calls[idx].Turns, tv)
					}
				}
			}
			tRows.Close()
		}
	}

	return calls, total, nil
}

// meaningfulTranscriptSQL matches call_turns with actual transcribed content,
// excluding empty/punctuation-only transcripts and non-Latin script ASR noise
// hallucinations (CJK, Kana, Hangul, Thai, Cyrillic, Arabic, Devanagari).
func meaningfulTranscriptSQL(alias string) string {
	return fmt.Sprintf(
		`btrim(%s.transcript) <> '' AND %s.transcript ~ '[A-Za-z0-9]' AND %s.transcript !~ E'[\\u0400-\\u04FF\\u0600-\\u06FF\\u0900-\\u097F\\u0E00-\\u0E7F\\u3040-\\u30FF\\u3400-\\u9FFF\\uAC00-\\uD7AF\\uF900-\\uFAFF]'`,
		alias, alias, alias,
	)
}

func (s *Server) listTalkgroups(ctx context.Context, systemSlug string, chatOnly bool, window string) ([]TalkgroupView, error) {
	var interval string
	switch window {
	case "6h":
		interval = "6 hours"
	case "24h":
		interval = "24 hours"
	case "7d":
		interval = "7 days"
	}

	var args []any
	var where []string
	arg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	if systemSlug != "" {
		where = append(where, "s.slug = "+arg(systemSlug))
	}

	var q string
	if chatOnly {
		turnWhere := fmt.Sprintf("ct.talkgroup_id = tg.id AND NOT ct.is_dead_air AND ct.stt_status = 'done' AND %s", meaningfulTranscriptSQL("ct"))
		if interval != "" {
			ivParam := arg(interval)
			where = append(where, "tg.last_call_at >= now() - "+ivParam+"::interval")
			turnWhere += " AND ct.turn_started_at >= now() - " + ivParam + "::interval"
		} else {
			where = append(where, "tg.last_call_at IS NOT NULL")
		}
		whereSQL := ""
		if len(where) > 0 {
			whereSQL = "WHERE " + strings.Join(where, " AND ")
		}
		q = fmt.Sprintf(`
			SELECT tg.id, tg.system_id, s.slug, s.display_name, tg.talkgroup_num, tg.channel_key,
			       tg.alpha_tag, tg.description, tg.category, tg.crypto_class,
			       tg.clear_call_count, tg.encrypted_event_count, tg.last_call_at, stats.last_tx,
			       stats.recent_count
			FROM talkgroups tg
			JOIN systems s ON s.id = tg.system_id
			JOIN LATERAL (
				SELECT COUNT(*) AS recent_count, MAX(ct.turn_started_at) AS last_tx
				FROM call_turns ct
				WHERE %s
			) stats ON stats.recent_count > 0
			%s
			ORDER BY s.display_name ASC, stats.last_tx DESC NULLS LAST, stats.recent_count DESC, tg.talkgroup_num ASC
			LIMIT 500
		`, turnWhere, whereSQL)
	} else {
		whereSQL := ""
		if len(where) > 0 {
			whereSQL = "WHERE " + strings.Join(where, " AND ")
		}
		countExpr := "tg.clear_call_count"
		if interval != "" {
			countExpr = fmt.Sprintf("(SELECT COUNT(*) FROM call_turns ct WHERE ct.talkgroup_id = tg.id AND NOT ct.is_dead_air AND ct.turn_started_at >= now() - %s::interval)", arg(interval))
		}
		q = fmt.Sprintf(`
			SELECT tg.id, tg.system_id, s.slug, s.display_name, tg.talkgroup_num, tg.channel_key,
			       tg.alpha_tag, tg.description, tg.category, tg.crypto_class,
			       tg.clear_call_count, tg.encrypted_event_count, tg.last_call_at, tg.last_chat_at,
			       %s AS recent_count
			FROM talkgroups tg
			JOIN systems s ON s.id = tg.system_id
			%s
			ORDER BY s.display_name ASC, tg.last_chat_at DESC NULLS LAST, tg.clear_call_count DESC, tg.talkgroup_num ASC
			LIMIT 500
		`, countExpr, whereSQL)
	}

	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TalkgroupView
	for rows.Next() {
		var t TalkgroupView
		if err := rows.Scan(
			&t.ID, &t.SystemID, &t.SystemSlug, &t.SystemName, &t.TalkgroupNum, &t.ChannelKey,
			&t.AlphaTag, &t.Description, &t.Category, &t.CryptoClass,
			&t.ClearCallCount, &t.EncryptedEventCount, &t.LastCallAt, &t.LastChatAt, &t.RecentCount,
		); err != nil {
			return nil, err
		}
		s.enrichTalkgroup(&t)
		out = append(out, t)
	}
	return out, nil
}

func (s *Server) getTalkgroup(ctx context.Context, tgID int64) (*TalkgroupView, error) {
	var t TalkgroupView
	err := s.pool.QueryRow(ctx, `
		SELECT tg.id, tg.system_id, s.slug, s.display_name, tg.talkgroup_num, tg.channel_key,
		       tg.alpha_tag, tg.description, tg.category, tg.crypto_class,
		       tg.clear_call_count, tg.encrypted_event_count, tg.last_call_at, tg.last_chat_at
		FROM talkgroups tg
		JOIN systems s ON s.id = tg.system_id
		WHERE tg.id = $1
	`, tgID).Scan(
		&t.ID, &t.SystemID, &t.SystemSlug, &t.SystemName, &t.TalkgroupNum, &t.ChannelKey,
		&t.AlphaTag, &t.Description, &t.Category, &t.CryptoClass,
		&t.ClearCallCount, &t.EncryptedEventCount, &t.LastCallAt, &t.LastChatAt,
	)
	if err != nil {
		return nil, err
	}
	s.enrichTalkgroup(&t)
	return &t, nil
}

func (s *Server) listSpeakers(ctx context.Context, systemSlug, search string) ([]SpeakerView, error) {
	var args []any
	var where []string
	arg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	if systemSlug != "" {
		where = append(where, "s.slug = "+arg(systemSlug))
	}
	if strings.TrimSpace(search) != "" {
		pat := "%" + strings.TrimSpace(search) + "%"
		p := arg(pat)
		where = append(where, fmt.Sprintf("(u.identity_value ILIKE %s OR u.alias ILIKE %s)", p, p))
	}
	whereSQL := ""
	if len(where) > 0 {
		whereSQL = "WHERE " + strings.Join(where, " AND ")
	}

	q := fmt.Sprintf(`
		SELECT u.id, u.system_id, s.slug, s.display_name, u.identity_kind, u.identity_value,
		       u.alias, u.alias_source, u.first_seen_at, u.last_seen_at,
		       COALESCE(agg.turn_cnt, 0), COALESCE(agg.airtime_ms, 0), COALESCE(agg.tg_cnt, 0)
		FROM units u
		JOIN systems s ON s.id = u.system_id
		LEFT JOIN LATERAL (
			SELECT COUNT(*) AS turn_cnt,
			       COALESCE(SUM(ct.cropped_duration_ms), 0) AS airtime_ms,
			       COUNT(DISTINCT ct.talkgroup_id) AS tg_cnt
			FROM call_turns ct
			WHERE ct.unit_id = u.id AND NOT ct.is_dead_air
		) agg ON true
		%s
		ORDER BY u.last_seen_at DESC, u.id DESC
		LIMIT 200
	`, whereSQL)

	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SpeakerView
	for rows.Next() {
		var u SpeakerView
		if err := rows.Scan(
			&u.ID, &u.SystemID, &u.SystemSlug, &u.SystemName, &u.IdentityKind, &u.IdentityValue,
			&u.Alias, &u.AliasSource, &u.FirstSeenAt, &u.LastSeenAt,
			&u.TurnCount, &u.AirtimeMs, &u.TalkgroupCount,
		); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, nil
}

func (s *Server) getSpeaker(ctx context.Context, unitID int64) (*SpeakerView, []TalkgroupView, []ChatTimelineItem, error) {
	var u SpeakerView
	err := s.pool.QueryRow(ctx, `
		SELECT u.id, u.system_id, s.slug, s.display_name, u.identity_kind, u.identity_value,
		       u.alias, u.alias_source, u.first_seen_at, u.last_seen_at,
		       COALESCE((SELECT COUNT(*) FROM call_turns ct WHERE ct.unit_id = u.id AND NOT ct.is_dead_air), 0),
		       COALESCE((SELECT SUM(ct.cropped_duration_ms) FROM call_turns ct WHERE ct.unit_id = u.id AND NOT ct.is_dead_air), 0),
		       COALESCE((SELECT COUNT(DISTINCT ct.talkgroup_id) FROM call_turns ct WHERE ct.unit_id = u.id AND NOT ct.is_dead_air), 0)
		FROM units u
		JOIN systems s ON s.id = u.system_id
		WHERE u.id = $1
	`, unitID).Scan(
		&u.ID, &u.SystemID, &u.SystemSlug, &u.SystemName, &u.IdentityKind, &u.IdentityValue,
		&u.Alias, &u.AliasSource, &u.FirstSeenAt, &u.LastSeenAt,
		&u.TurnCount, &u.AirtimeMs, &u.TalkgroupCount,
	)
	if err != nil {
		return nil, nil, nil, err
	}

	tgRows, err := s.pool.Query(ctx, `
		SELECT tg.id, tg.system_id, s.slug, s.display_name, tg.talkgroup_num, tg.channel_key,
		       tg.alpha_tag, tg.description, tg.category, tg.crypto_class,
		       COUNT(ct.id) AS cnt
		FROM call_turns ct
		JOIN talkgroups tg ON tg.id = ct.talkgroup_id
		JOIN systems s ON s.id = tg.system_id
		WHERE ct.unit_id = $1 AND NOT ct.is_dead_air
		GROUP BY tg.id, s.slug, s.display_name
		ORDER BY cnt DESC
		LIMIT 20
	`, unitID)
	var tgs []TalkgroupView
	if err == nil {
		for tgRows.Next() {
			var t TalkgroupView
			if err := tgRows.Scan(
				&t.ID, &t.SystemID, &t.SystemSlug, &t.SystemName, &t.TalkgroupNum, &t.ChannelKey,
				&t.AlphaTag, &t.Description, &t.Category, &t.CryptoClass, &t.RecentCount,
			); err == nil {
				s.enrichTalkgroup(&t)
				tgs = append(tgs, t)
			}
		}
		tgRows.Close()
	}

	turnRows, err := s.pool.Query(ctx, `
		SELECT ct.id, ct.turn_started_at, ct.call_id, ct.talkgroup_id, ct.cropped_duration_ms,
		       c.freq_hz, c.emergency, ct.stt_status, ct.stt_model, ct.transcript,
		       s.slug, tg.talkgroup_num, tg.channel_key,
		       COALESCE(NULLIF(tg.alpha_tag, ''), 'TG ' || tg.talkgroup_num::text)
		FROM call_turns ct
		JOIN calls c ON c.id = ct.call_id
		JOIN talkgroups tg ON tg.id = ct.talkgroup_id
		JOIN systems s ON s.id = tg.system_id
		WHERE ct.unit_id = $1 AND NOT ct.is_dead_air AND c.audio_status = 'done'
		ORDER BY ct.turn_started_at DESC, ct.id DESC
		LIMIT 60
	`, unitID)
	var items []ChatTimelineItem
	if err == nil {
		for turnRows.Next() {
			var it ChatTimelineItem
			var cid uuid.UUID
			var tgSysSlug, tgChannelKey string
			var tgNum int
			if err := turnRows.Scan(
				&it.ItemID, &it.OccurredAt, &cid, &it.TalkgroupID, &it.DurationMs,
				&it.FreqHz, &it.Emergency, &it.STTStatus, &it.STTModel, &it.Transcript,
				&tgSysSlug, &tgNum, &tgChannelKey, &it.SpeakerLabel,
			); err == nil {
				it.SpeakerLabel = s.enrichTalkgroupLabel(tgSysSlug, tgNum, tgChannelKey, it.SpeakerLabel)
				it.Kind = "turn"
				it.CallID = cid.String()
				it.AudioURL = fmt.Sprintf("/audio/turns/%d", it.ItemID)
				items = append(items, it)
			}
		}
		turnRows.Close()
	}

	return &u, tgs, items, nil
}

func (s *Server) listActivity(ctx context.Context, systemSlug string, tgID, freq int64, stateFilter string, limit int) ([]ActivityEventView, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	var args []any
	var where []string
	arg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	if systemSlug != "" {
		where = append(where, "s.slug = "+arg(systemSlug))
	}
	if tgID > 0 {
		where = append(where, "e.talkgroup_id = "+arg(tgID))
	}
	if freq > 0 {
		where = append(where, "e.freq_hz = "+arg(freq))
	}
	switch stateFilter {
	case "recorded":
		where = append(where, "e.call_id IS NOT NULL")
	case "encrypted":
		where = append(where, "e.encrypted_observed")
	case "":
	default:
		where = append(where, "e.capture_state = "+arg(stateFilter))
	}
	whereSQL := ""
	if len(where) > 0 {
		whereSQL = "WHERE " + strings.Join(where, " AND ")
	}
	limArg := arg(limit)

	q := fmt.Sprintf(`
		SELECT e.id, e.system_id, s.slug, s.display_name, e.talkgroup_id, tg.talkgroup_num,
		       COALESCE(NULLIF(tg.alpha_tag, ''), NULLIF(tg.channel_key, ''), 'TG ' || tg.talkgroup_num::text),
		       e.unit_id, COALESCE(NULLIF(u.alias, ''), u.identity_value, ''),
		       e.call_id, e.collector_id, e.protocol, e.occurred_at, e.freq_hz,
		       e.in_window, e.clear_observed, e.encrypted_observed, e.recording_expected,
		       e.capture_state, e.encryption_alg
		FROM (
 SELECT id,system_id,talkgroup_id,unit_id,call_id,collector_id,protocol,occurred_at,freq_hz,in_window,clear_observed,encrypted_observed,recording_expected,capture_state,encryption_alg
 FROM radio_events WHERE call_id IS NULL
 UNION ALL
 SELECT 0,system_id,talkgroup_id,(SELECT unit_id FROM call_turns WHERE call_id=calls.id ORDER BY turn_idx LIMIT 1),
        id,collector_id,protocol,started_at,freq_hz,true,true,false,true,'complete',''
 FROM calls
 ) e
 JOIN systems s ON s.id=e.system_id
 JOIN talkgroups tg ON tg.id=e.talkgroup_id
 LEFT JOIN units u ON u.id=e.unit_id
 %s
		ORDER BY e.occurred_at DESC, e.id DESC
		LIMIT %s
	`, whereSQL, limArg)

	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ActivityEventView
	for rows.Next() {
		var ev ActivityEventView
		var cid *uuid.UUID
		if err := rows.Scan(
			&ev.ID, &ev.SystemID, &ev.SystemSlug, &ev.SystemName, &ev.TalkgroupID, &ev.TalkgroupNum,
			&ev.TalkgroupLabel, &ev.UnitID, &ev.SpeakerLabel, &cid, &ev.CollectorID, &ev.Protocol,
			&ev.OccurredAt, &ev.FreqHz, &ev.InWindow, &ev.ClearObserved, &ev.EncryptedObserved,
			&ev.RecordingExpected, &ev.CaptureState, &ev.EncryptionAlg,
		); err != nil {
			return nil, err
		}
		if cid != nil {
			cs := cid.String()
			ev.CallID = &cs
		}
		ev.DerivedStatus = deriveEventStatus(ev)
		s.enrichActivity(&ev)
		out = append(out, ev)
	}
	return out, nil
}

func deriveEventStatus(e ActivityEventView) string {
	if e.CallID != nil {
		return "recorded_clear"
	}
	if e.EncryptedObserved {
		return "encrypted"
	}
	if e.CaptureState == "observing" {
		if time.Since(e.OccurredAt) > 60*time.Second {
			return "capture_unknown"
		}
		if e.InWindow {
			return "in_window_started"
		}
		return "out_of_band"
	}
	if !e.RecordingExpected || e.CaptureState == "unavailable" {
		if e.ClearObserved {
			return "missed_clear"
		}
		return "missed_unknown"
	}
	return "awaiting_upload"
}

// loadChatTimeline fetches a keyset-paginated chronological page of playable turns + missed-transmission gaps
// AND the committed feed_changes cursor in a single REPEATABLE READ transaction (closing the snapshot/SSE race).
func (s *Server) loadChatTimeline(ctx context.Context, tgID int64, before *ChatCursor, limit int) ([]ChatTimelineItem, string, int64, error) {
	if limit <= 0 || limit > 100 {
		limit = 60
	}

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, "", 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var feedCursor int64
	_ = tx.QueryRow(ctx, "SELECT COALESCE(MAX(id), 0) FROM feed_changes").Scan(&feedCursor)

	var args []any
	args = append(args, tgID)
	cursorFilter := ""
	if before != nil {
		args = append(args, before.OccurredAt, before.Kind, before.ItemID)
		cursorFilter = "WHERE (occurred_at, kind, item_id) < ($2, $3, $4)"
	}
	args = append(args, limit+1)
	limParam := fmt.Sprintf("$%d", len(args))

	q := fmt.Sprintf(`
		WITH merged AS (
			SELECT 'turn'::text AS kind,
			       t.id AS item_id,
			       t.turn_started_at AS occurred_at,
			       t.call_id::text AS call_id,
			       t.talkgroup_id,
			       t.unit_id,
			       COALESCE(u.identity_value, '') AS speaker_id,
			       COALESCE(NULLIF(t.observed_alias, ''), NULLIF(u.alias, ''), u.identity_value, 'Unknown') AS speaker_label,
			       t.cropped_duration_ms AS duration_ms,
			       c.freq_hz,
			       c.emergency,
			       t.stt_status,
			       t.stt_model,
			       t.transcript,
			       ''::text AS gap_status,
			       false AS encrypted
			FROM call_turns t
			JOIN calls c ON c.id = t.call_id
			LEFT JOIN units u ON u.id = t.unit_id
			WHERE t.talkgroup_id = $1
			  AND NOT t.is_dead_air
			  AND c.audio_status = 'done'
			  AND (t.stt_status <> 'done' OR (%s))

			UNION ALL

			SELECT 'gap'::text AS kind,
			       e.id AS item_id,
			       e.occurred_at,
			       ''::text AS call_id,
			       e.talkgroup_id,
			       e.unit_id,
			       COALESCE(u.identity_value, '') AS speaker_id,
			       COALESCE(NULLIF(u.alias, ''), u.identity_value, '') AS speaker_label,
			       0 AS duration_ms,
			       e.freq_hz,
			       false AS emergency,
			       ''::text AS stt_status,
			       ''::text AS stt_model,
			       ''::text AS transcript,
			       CASE WHEN e.clear_observed THEN 'missed_clear' ELSE 'missed_unknown' END AS gap_status,
			       e.encrypted_observed AS encrypted
			FROM radio_events e
			LEFT JOIN units u ON u.id = e.unit_id
			WHERE e.talkgroup_id = $1
			  AND e.call_id IS NULL
			  AND NOT e.encrypted_observed
			  AND e.capture_state <> 'observing'
			  AND (NOT e.recording_expected OR e.capture_state = 'unavailable')
		)
		SELECT kind, item_id, occurred_at, call_id, talkgroup_id, unit_id,
		       speaker_id, speaker_label, duration_ms, freq_hz, emergency,
		       stt_status, stt_model, transcript, gap_status, encrypted
		FROM merged
		%s
		ORDER BY occurred_at DESC, kind DESC, item_id DESC
		LIMIT %s
	`, meaningfulTranscriptSQL("t"), cursorFilter, limParam)

	rows, err := tx.Query(ctx, q, args...)
	if err != nil {
		return nil, "", feedCursor, err
	}
	var desc []ChatTimelineItem
	for rows.Next() {
		var it ChatTimelineItem
		if err := rows.Scan(
			&it.Kind, &it.ItemID, &it.OccurredAt, &it.CallID, &it.TalkgroupID, &it.UnitID,
			&it.SpeakerID, &it.SpeakerLabel, &it.DurationMs, &it.FreqHz, &it.Emergency,
			&it.STTStatus, &it.STTModel, &it.Transcript, &it.GapStatus, &it.Encrypted,
		); err != nil {
			rows.Close()
			return nil, "", feedCursor, err
		}
		if it.Kind == "turn" {
			it.AudioURL = fmt.Sprintf("/audio/turns/%d", it.ItemID)
			it.RawAudioURL = fmt.Sprintf("/audio/calls/%s/raw", it.CallID)
		}
		desc = append(desc, it)
	}
	rows.Close()

	hasMore := len(desc) > limit
	if hasMore {
		desc = desc[:limit]
	}

	// Reverse to oldest-to-newest chronological display order.
	for i, j := 0, len(desc)-1; i < j; i, j = i+1, j-1 {
		desc[i], desc[j] = desc[j], desc[i]
	}

	nextCursor := ""
	if hasMore && len(desc) > 0 {
		oldest := desc[0]
		nextCursor = encodeChatCursor(ChatCursor{
			OccurredAt: oldest.OccurredAt,
			Kind:       oldest.Kind,
			ItemID:     oldest.ItemID,
		})
	}

	return desc, nextCursor, feedCursor, nil
}
