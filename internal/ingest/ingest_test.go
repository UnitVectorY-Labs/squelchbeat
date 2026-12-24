package ingest

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	collectorv1 "github.com/UnitVectorY-Labs/squelchbeat/gen/collector/v1"
)

func TestTokenRegistryAuthAndDuplicateRejection(t *testing.T) {
	sum := sha256.Sum256([]byte("secret-token-1"))
	digest := hex.EncodeToString(sum[:])

	reg, err := NewStaticTokenRegistry([]TokenEntry{
		{TokenSHA256: digest, CollectorID: "edge-a:receiver-0", SystemSlugs: []string{"county-p25"}},
	})
	if err != nil {
		t.Fatalf("NewStaticTokenRegistry: %v", err)
	}

	cred, ok := reg.Authenticate("secret-token-1")
	if !ok || cred.CollectorID != "edge-a:receiver-0" || !cred.AllowsSystem("county-p25") || cred.AllowsSystem("other") {
		t.Fatalf("unexpected auth result: ok=%v cred=%+v", ok, cred)
	}
	if _, ok := reg.Authenticate("wrong-token"); ok {
		t.Fatal("expected wrong token to fail")
	}

	// Duplicate digest must be rejected.
	if _, err := NewStaticTokenRegistry([]TokenEntry{
		{TokenSHA256: digest, CollectorID: "edge-a:receiver-0", SystemSlugs: []string{"county-p25"}},
		{TokenSHA256: digest, CollectorID: "edge-b:receiver-0", SystemSlugs: []string{"county-p25"}},
	}); err == nil {
		t.Fatal("expected duplicate digest to be rejected")
	}
}

func TestValidateSpeakerAndProtocolFields(t *testing.T) {
	alias := "Unit 101"
	ns, _, err := validateSpeaker(&collectorv1.Speaker{
		Kind:        collectorv1.SpeakerKind_SPEAKER_KIND_RADIO_ID,
		Value:       "0012345",
		Alias:       &alias,
		AliasSource: collectorv1.AliasSource_ALIAS_SOURCE_OTA,
	}, "speaker")
	if err != nil {
		t.Fatalf("validateSpeaker radio_id: %v", err)
	}
	if ns.Value != "12345" || ns.Alias != "Unit 101" || ns.AliasSource != "ota" {
		t.Fatalf("unexpected normalized speaker: %+v", ns)
	}

	// Numeric ID 0 must be rejected.
	if _, _, err := validateSpeaker(&collectorv1.Speaker{
		Kind:  collectorv1.SpeakerKind_SPEAKER_KIND_RADIO_ID,
		Value: "0",
	}, "speaker"); err == nil {
		t.Fatal("expected radio_id 0 to be rejected")
	}

	// Callsign uppercased.
	cs, _, err := validateSpeaker(&collectorv1.Speaker{
		Kind:  collectorv1.SpeakerKind_SPEAKER_KIND_CALLSIGN,
		Value: " w1aw-1 ",
	}, "speaker")
	if err != nil || cs.Value != "W1AW-1" {
		t.Fatalf("expected W1AW-1, got %+v err=%v", cs, err)
	}

	// Protocol compatibility checks.
	cc := int32(5)
	if _, err := validateProtocolFields("p25", &cc, nil, nil, nil, "meta"); err == nil {
		t.Fatal("expected color_code on p25 to fail")
	}
	if _, err := validateProtocolFields("dmr", &cc, nil, nil, nil, "meta"); err != nil {
		t.Fatalf("expected color_code on dmr to pass: %v", err)
	}
}
