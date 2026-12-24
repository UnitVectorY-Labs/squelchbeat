package collector

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	collectorv1 "github.com/UnitVectorY-Labs/squelchbeat/gen/collector/v1"
	"github.com/UnitVectorY-Labs/squelchbeat/internal/audio"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TrunkRecorderConfig defines the P25 trunk-recorder adapter settings.
type TrunkRecorderConfig struct {
	CollectorID     string
	CollectorName   string
	Host            string
	RecordingsDir   string
	LogDir, LogZone string
	TrunkConfig     string            // path to trunk-recorder config.json
	TalkgroupsCSV   string            // optional trunk-recorder talkgroups.csv
	SystemSlug      string            // default system slug if shortName mapping not set
	SiteSlug        string            // default site slug
	SystemMap       map[string]string // trunk-recorder shortName -> canonical system_slug
	SiteMap         map[string]string // trunk-recorder shortName -> canonical site_slug
	MaxAgeHours     int               // optional max file age to ingest (0 = unlimited)
}

type trConfigJSON struct {
	Sources []struct {
		Center float64 `json:"center"`
		Rate   float64 `json:"rate"`
		Device string  `json:"device"`
		Driver string  `json:"driver"`
	} `json:"sources"`
	Systems []struct {
		ShortName       string    `json:"shortName"`
		ControlChannels []float64 `json:"control_channels"`
	} `json:"systems"`
}

type trCallJSON struct {
	Freq           int64  `json:"freq"`
	FreqError      int32  `json:"freq_error"`
	StartTime      int64  `json:"start_time"`
	StopTime       int64  `json:"stop_time"`
	StartTimeMs    int64  `json:"start_time_ms"`
	StopTimeMs     int64  `json:"stop_time_ms"`
	CallLength     int    `json:"call_length"`
	Talkgroup      int32  `json:"talkgroup"`
	TalkgroupTag   string `json:"talkgroup_tag"`
	TalkgroupDesc  string `json:"talkgroup_description"`
	TalkgroupGroup string `json:"talkgroup_group"`
	Emergency      int    `json:"emergency"`
	Encrypted      int    `json:"encrypted"`
	ShortName      string `json:"short_name"`
	CallNum        int64  `json:"call_num"`
	SrcList        []struct {
		Src       int64   `json:"src"`
		Time      int64   `json:"time"`
		Pos       float64 `json:"pos"`
		Emergency int     `json:"emergency"`
		Tag       string  `json:"tag"`
	} `json:"srcList"`
}

type tgCSVMeta struct {
	AlphaTag    string
	Description string
	Category    string
}

// RunTrunkRecorderAdapter watches trunk-recorder completed WAV/JSON pairs and feeds them into the Outbox.
func RunTrunkRecorderAdapter(ctx context.Context, cfg TrunkRecorderConfig, outbox *Outbox, logger *slog.Logger) {
	// Backfilling logs can take minutes on SD storage. Keep the WAV scan independent.
	if logs := newLogReader(cfg, logger); logs != nil {
		go func() {
			tick := time.NewTicker(3 * time.Second)
			defer tick.Stop()
			for {
				logs.scan(ctx, cfg, outbox, logger)
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
			}
		}()
	}
	tgMap := loadTalkgroupsCSV(cfg.TalkgroupsCSV)
	seen := make(map[string]struct{})
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()

	scanOnce := func() {
		if cfg.RecordingsDir == "" {
			return
		}
		var cutoff time.Time
		if cfg.MaxAgeHours > 0 {
			cutoff = time.Now().Add(-time.Duration(cfg.MaxAgeHours) * time.Hour)
		}

		type candidate struct {
			path    string
			rel     string
			modTime time.Time
		}
		var candidates []candidate

		_ = filepath.WalkDir(cfg.RecordingsDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".json") {
				return nil
			}
			rel, err := filepath.Rel(cfg.RecordingsDir, p)
			if err != nil {
				return nil
			}
			if _, ok := seen[rel]; ok {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return nil
			}
			if !cutoff.IsZero() && info.ModTime().Before(cutoff) {
				seen[rel] = struct{}{}
				return nil
			}
			if outbox.HasSourceKey(rel) {
				seen[rel] = struct{}{}
				return nil
			}
			candidates = append(candidates, candidate{path: p, rel: rel, modTime: info.ModTime()})
			return nil
		})

		// Process newest files first so live traffic is never delayed behind historical backfill.
		sort.Slice(candidates, func(i, j int) bool { return candidates[i].modTime.After(candidates[j].modTime) })

		// Bound per-tick ingestion batch so CPU/IO stay smooth on Raspberry Pi hardware.
		limit := min(len(candidates), 40)
		for _, c := range candidates[:limit] {
			p := c.path
			rel := c.rel
			wavPath := strings.TrimSuffix(p, ".json") + ".wav"
			rawJSON, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			var meta trCallJSON
			if err := json.Unmarshal(rawJSON, &meta); err != nil {
				seen[rel] = struct{}{}
				continue
			}

			sysSlug := cfg.SystemSlug
			if mapped, ok := cfg.SystemMap[meta.ShortName]; ok && mapped != "" {
				sysSlug = mapped
			}
			siteSlug := cfg.SiteSlug
			if mapped, ok := cfg.SiteMap[meta.ShortName]; ok && mapped != "" {
				siteSlug = mapped
			}
			if sysSlug == "" || siteSlug == "" {
				seen[rel] = struct{}{}
				continue
			}

			var startedAt, endedAt time.Time
			if meta.StartTimeMs > 1_000_000_000_000 {
				startedAt = time.UnixMilli(meta.StartTimeMs).UTC()
			} else if meta.StartTime > 1_000_000_000 {
				startedAt = time.Unix(meta.StartTime, 0).UTC()
			} else {
				startedAt = c.modTime.UTC()
			}
			if meta.StopTimeMs > 1_000_000_000_000 {
				endedAt = time.UnixMilli(meta.StopTimeMs).UTC()
			} else if meta.StopTime > 1_000_000_000 {
				endedAt = time.Unix(meta.StopTime, 0).UTC()
			}
			if !endedAt.After(startedAt) {
				dur := max(1, meta.CallLength)
				endedAt = startedAt.Add(time.Duration(dur) * time.Second)
			}

			txID := uuid.Must(uuid.NewV7()).String()

			// Encrypted transmissions are sent as RF EventSnapshots, never clear audio calls.
			if meta.Encrypted != 0 {
				var sp *collectorv1.Speaker
				for _, s := range meta.SrcList {
					if s.Src > 0 {
						sp = &collectorv1.Speaker{
							Kind:  collectorv1.SpeakerKind_SPEAKER_KIND_RADIO_ID,
							Value: strconv.FormatInt(s.Src, 10),
						}
						break
					}
				}
				callNum := meta.CallNum
				ev := &collectorv1.EventSnapshot{
					TransmissionId:    txID,
					Revision:          1,
					SystemSlug:        sysSlug,
					Protocol:          collectorv1.Protocol_PROTOCOL_P25,
					SiteSlug:          siteSlug,
					TalkgroupNum:      max(int32(0), meta.Talkgroup),
					OccurredAt:        timestamppb.New(startedAt),
					FreqHz:            meta.Freq,
					InWindow:          true,
					ClearObserved:     false,
					EncryptedObserved: true,
					RecordingExpected: false,
					CaptureState:      collectorv1.CaptureState_CAPTURE_STATE_COMPLETE,
					EndedAt:           timestamppb.New(endedAt),
					Speaker:           sp,
					ExternalCallNum:   &callNum,
				}
				if err := outbox.EnqueueEvent(rel, ev); err != nil {
					logger.Warn("enqueue encrypted event failed", "file", rel, "err", err)
				} else {
					seen[rel] = struct{}{}
				}
				continue
			}

			// Clear call: require completed valid WAV file.
			wavBytes, err := os.ReadFile(wavPath)
			if err != nil {
				continue
			}
			wavInfo, err := audio.ValidatePCM16WAV(wavBytes)
			if err != nil {
				seen[rel] = struct{}{}
				continue
			}

			alphaTag := strings.TrimSpace(meta.TalkgroupTag)
			desc := strings.TrimSpace(meta.TalkgroupDesc)
			cat := strings.TrimSpace(meta.TalkgroupGroup)
			if csvMeta, ok := tgMap[int(meta.Talkgroup)]; ok {
				if alphaTag == "" {
					alphaTag = csvMeta.AlphaTag
				}
				if desc == "" {
					desc = csvMeta.Description
				}
				if cat == "" {
					cat = csvMeta.Category
				}
			}

			turns := buildP25Turns(meta.SrcList, wavInfo.DurationMs)
			callNum := meta.CallNum
			bc := &collectorv1.BeginCall{
				TransmissionId: txID,
				Meta: &collectorv1.CallMetadata{
					SystemSlug:      sysSlug,
					Protocol:        collectorv1.Protocol_PROTOCOL_P25,
					SiteSlug:        siteSlug,
					StartedAt:       timestamppb.New(startedAt),
					EndedAt:         timestamppb.New(endedAt),
					FreqHz:          meta.Freq,
					TalkgroupNum:    max(int32(0), meta.Talkgroup),
					AlphaTag:        alphaTag,
					Description:     desc,
					Category:        cat,
					Turns:           turns,
					ExternalCallNum: &callNum,
					FreqErrorHz:     meta.FreqError,
					Emergency:       meta.Emergency != 0,
				},
			}

			if err := outbox.EnqueueCall(rel, bc, wavBytes); err != nil {
				logger.Warn("enqueue call failed", "file", rel, "err", err)
			} else {
				seen[rel] = struct{}{}
			}
		}
	}

	scanOnce()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			scanOnce()
		}
	}
}

// BuildTrunkRecorderHeartbeat reads trunk-recorder's config.json to produce a current Heartbeat snapshot.
func BuildTrunkRecorderHeartbeat(cfg TrunkRecorderConfig) HeartbeatBuilder {
	return func(offline bool, _ OutboxStats) *collectorv1.Heartbeat {
		raw, err := os.ReadFile(cfg.TrunkConfig)
		if err != nil {
			return nil
		}
		var trCfg trConfigJSON
		if err := json.Unmarshal(raw, &trCfg); err != nil || len(trCfg.Sources) == 0 {
			return nil
		}
		src := trCfg.Sources[0]
		center := int64(math.Round(src.Center))
		rate := int64(math.Round(src.Rate))
		if center <= 0 || rate <= 0 {
			return nil
		}
		minHz := center - rate/2 + 50000
		maxHz := center + rate/2 - 50000

		status := collectorv1.CollectorStatus_COLLECTOR_STATUS_ONLINE
		chState := collectorv1.ChannelState_CHANNEL_STATE_RUNNING
		if offline {
			status = collectorv1.CollectorStatus_COLLECTOR_STATUS_OFFLINE
			chState = collectorv1.ChannelState_CHANNEL_STATE_OFFLINE
		}

		var memberships []*collectorv1.SystemMembership
		for _, sys := range trCfg.Systems {
			sysSlug := cfg.SystemSlug
			if m, ok := cfg.SystemMap[sys.ShortName]; ok && m != "" {
				sysSlug = m
			}
			siteSlug := cfg.SiteSlug
			if m, ok := cfg.SiteMap[sys.ShortName]; ok && m != "" {
				siteSlug = m
			}
			if sysSlug == "" || siteSlug == "" {
				continue
			}
			var chs []*collectorv1.ChannelObservation
			for _, f := range sys.ControlChannels {
				fhz := int64(math.Round(f))
				if fhz > 0 {
					chs = append(chs, &collectorv1.ChannelObservation{
						FreqHz: fhz,
						Role:   collectorv1.ChannelRole_CHANNEL_ROLE_CONTROL,
						State:  chState,
					})
				}
			}
			memberships = append(memberships, &collectorv1.SystemMembership{
				SystemSlug: sysSlug,
				SiteSlug:   siteSlug,
				Channels:   chs,
			})
		}

		dev := strings.TrimSpace(src.Device)
		if dev == "" {
			dev = strings.TrimSpace(src.Driver)
		}
		if dev == "" {
			dev = "SDR"
		}
		name := cfg.CollectorName
		if name == "" {
			name = fmt.Sprintf("%s P25 Trunk Recorder", cfg.Host)
		}

		return &collectorv1.Heartbeat{
			Status:        status,
			Name:          name,
			Host:          cfg.Host,
			Device:        dev,
			CollectorType: collectorv1.CollectorType_COLLECTOR_TYPE_TRUNK_RECORDER,
			Mode:          collectorv1.CollectorMode_COLLECTOR_MODE_TRUNK,
			ProfileName:   "p25",
			RfWindow: &collectorv1.RFWindow{
				CenterHz:     center,
				SampleRateHz: rate,
				MinHz:        minHz,
				MaxHz:        maxHz,
			},
			Memberships: memberships,
		}
	}
}

func buildP25Turns(srcList []struct {
	Src       int64   `json:"src"`
	Time      int64   `json:"time"`
	Pos       float64 `json:"pos"`
	Emergency int     `json:"emergency"`
	Tag       string  `json:"tag"`
}, wavDurationMs int) []*collectorv1.CallTurnInput {
	if len(srcList) == 0 || wavDurationMs <= 0 {
		return nil
	}

	type rawEntry struct {
		posMs int32
		src   int64
		tag   string
	}
	entries := make([]rawEntry, 0, len(srcList))
	for _, s := range srcList {
		ms := int32(math.Round(s.Pos * 1000.0))
		if ms < 0 {
			ms = 0
		}
		if ms >= int32(wavDurationMs) {
			continue
		}
		entries = append(entries, rawEntry{posMs: ms, src: s.Src, tag: strings.TrimSpace(s.Tag)})
	}
	if len(entries) == 0 {
		return nil
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].posMs < entries[j].posMs })

	// Deduplicate identical start positions, preferring known positive speaker IDs.
	var dedup []rawEntry
	for _, e := range entries {
		if len(dedup) > 0 && dedup[len(dedup)-1].posMs == e.posMs {
			if dedup[len(dedup)-1].src <= 0 && e.src > 0 {
				dedup[len(dedup)-1] = e
			}
			continue
		}
		dedup = append(dedup, e)
	}

	var turns []*collectorv1.CallTurnInput
	for i, e := range dedup {
		endMs := int32(wavDurationMs)
		if i+1 < len(dedup) {
			endMs = dedup[i+1].posMs
		}
		if endMs <= e.posMs {
			continue
		}
		var sp *collectorv1.Speaker
		if e.src > 0 {
			sp = &collectorv1.Speaker{
				Kind:  collectorv1.SpeakerKind_SPEAKER_KIND_RADIO_ID,
				Value: strconv.FormatInt(e.src, 10),
			}
			if e.tag != "" {
				tag := e.tag
				sp.Alias = &tag
				sp.AliasSource = collectorv1.AliasSource_ALIAS_SOURCE_OTA
			}
		}
		turns = append(turns, &collectorv1.CallTurnInput{
			TurnIdx: int32(len(turns)),
			Speaker: sp,
			StartMs: e.posMs,
			EndMs:   endMs,
		})
	}
	return turns
}

func loadTalkgroupsCSV(path string) map[int]tgCSVMeta {
	out := make(map[int]tgCSVMeta)
	if path == "" {
		return out
	}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer func() { _ = f.Close() }()
	r := csv.NewReader(f)
	r.FieldsPerRecord = -1
	rows, err := r.ReadAll()
	if err != nil {
		return out
	}
	for i, row := range rows {
		if len(row) < 4 {
			continue
		}
		if i == 0 && strings.EqualFold(strings.TrimSpace(row[0]), "Decimal") {
			continue
		}
		tgNum, err := strconv.Atoi(strings.TrimSpace(row[0]))
		if err != nil || tgNum < 0 {
			continue
		}
		m := tgCSVMeta{AlphaTag: strings.TrimSpace(row[3])}
		if len(row) > 4 {
			m.Description = strings.TrimSpace(row[4])
		}
		if len(row) > 5 {
			m.Category = strings.TrimSpace(row[5])
		}
		out[tgNum] = m
	}
	return out
}
