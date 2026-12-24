package collector

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	collectorv1 "github.com/UnitVectorY-Labs/squelchbeat/gen/collector/v1"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Trunk Recorder emits no call file for grants rejected before recording.
var skippedEncrypted = regexp.MustCompile(`^\[([^]]+)\] \(info\)\s+\[([^]]+)\]\s+(\d+)C\s+TG:\s*(\d+)\s+Freq:\s*(\d+)\.(\d{6}) MHz\s+Not Recording: ENCRYPTED\b`)

type logReader struct {
	zone    *time.Location
	offsets map[string]int64
}

func newLogReader(cfg TrunkRecorderConfig, logger *slog.Logger) *logReader {
	if cfg.LogDir == "" {
		return nil
	}
	zone, err := time.LoadLocation(cfg.LogZone)
	if err != nil {
		logger.Error("invalid recorder log zone", "err", err)
		return nil
	}
	return &logReader{zone, map[string]int64{}}
}
func (l *logReader) parse(line string, cfg TrunkRecorderConfig) *collectorv1.EventSnapshot {
	if !strings.Contains(line, "Not Recording: ENCRYPTED") {
		return nil
	}
	m := skippedEncrypted.FindStringSubmatch(line)
	if m == nil {
		return nil
	}
	at, err := time.ParseInLocation("2006-01-02 15:04:05", m[1], l.zone)
	if err != nil {
		return nil
	}
	sys, site := cfg.SystemMap[m[2]], cfg.SiteMap[m[2]]
	if sys == "" || site == "" {
		return nil
	}
	num, e1 := strconv.ParseInt(m[3], 10, 64)
	tg, e2 := strconv.ParseInt(m[4], 10, 32)
	hz, e3 := strconv.ParseInt(m[5]+m[6], 10, 64)
	if e1 != nil || e2 != nil || e3 != nil || hz <= 0 {
		return nil
	}
	key := fmt.Sprintf("%s/%s/%s/%d/%d", cfg.CollectorID, sys, site, num, at.UnixMicro())
	// A point observation. Terminal snapshots require a positive interval.
	return &collectorv1.EventSnapshot{
		TransmissionId: uuid.NewSHA1(uuid.NameSpaceURL, []byte(key)).String(), Revision: 1,
		SystemSlug: sys, SiteSlug: site, Protocol: collectorv1.Protocol_PROTOCOL_P25,
		TalkgroupNum: int32(tg), FreqHz: hz, ExternalCallNum: &num,
		OccurredAt: timestamppb.New(at), EndedAt: timestamppb.New(at.Add(time.Microsecond)),
		InWindow: true, EncryptedObserved: true, CaptureState: collectorv1.CaptureState_CAPTURE_STATE_COMPLETE,
	}
}
func (l *logReader) scan(ctx context.Context, cfg TrunkRecorderConfig, outbox *Outbox, logger *slog.Logger) {
	paths, err := filepath.Glob(filepath.Join(cfg.LogDir, "*.log"))
	if err != nil {
		return
	}
	age, _ := strconv.Atoi(os.Getenv("TRUNK_LOG_HOURS"))
	if age <= 0 {
		age = 24
	}
	cutoff := time.Now().Add(-time.Duration(age) * time.Hour)
	for _, p := range paths {
		info, err := os.Lstat(p)
		if err != nil || !info.Mode().IsRegular() || info.ModTime().Before(cutoff) {
			delete(l.offsets, p)
			continue
		}
		if info.Size() == l.offsets[p] {
			continue
		}
		if info.Size() < l.offsets[p] {
			l.offsets[p] = 0
		}
		f, err := os.Open(p)
		if err != nil {
			logger.Warn("open recorder log", "err", err)
			continue
		}
		_, err = f.Seek(l.offsets[p], 0)
		if err == nil {
			r := bufio.NewReader(f)
			for ctx.Err() == nil {
				line, readErr := r.ReadString('\n')
				if readErr != nil {
					break
				} // Retry partial lines once the writer finishes.
				ev := l.parse(line, cfg)
				if ev != nil && !ev.OccurredAt.AsTime().Before(cutoff) && !outbox.HasSourceKey("encrypted/"+ev.TransmissionId) {
					if err = outbox.EnqueueEvent("encrypted/"+ev.TransmissionId, ev); err != nil {
						logger.Warn("enqueue encrypted grant", "err", err)
						break
					}
				}
				l.offsets[p] += int64(len(line))
			}
		}
		f.Close()
	}
}
