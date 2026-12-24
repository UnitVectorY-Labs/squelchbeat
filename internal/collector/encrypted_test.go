package collector

import (
	"strings"
	"testing"
	"time"
)

func TestSkippedEncrypted(t *testing.T) {
	cfg := TrunkRecorderConfig{SystemMap: map[string]string{"a": "test"}, SiteMap: map[string]string{"a": "one"}}
	r := logReader{zone: time.FixedZone("test", -5*3600)}
	line := "[2026-01-01 03:04:05.123456] (info)   [a]  34C TG:   12 Freq: 851.125000 MHz Not Recording: ENCRYPTED - src: 0"
	e := r.parse(line, cfg)
	if e == nil || e.FreqHz != 851125000 || e.TalkgroupNum != 12 || e.OccurredAt.AsTime().Hour() != 8 || !e.EncryptedObserved || e.TransmissionId != r.parse(line, cfg).TransmissionId {
		t.Fatal(e)
	}
	if r.parse(strings.Replace(line, "Not Recording: ENCRYPTED", "Removing encrypted transmission", 1), cfg) != nil {
		t.Fatal("duplicate teardown")
	}
}
