package ingest

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	collectorv1 "github.com/UnitVectorY-Labs/squelchbeat/gen/collector/v1"
	"github.com/google/uuid"
)

var (
	slugRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	callsignRe = regexp.MustCompile(`^[A-Z0-9/-]{1,64}$`)
)

func isValidSlug(s string) bool {
	return slugRe.MatchString(s)
}

func isValidCollectorID(s string) bool {
	if len(s) < 1 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c >= 0x7f {
			return false
		}
	}
	return true
}

func protocolToString(p collectorv1.Protocol) (string, bool) {
	switch p {
	case collectorv1.Protocol_PROTOCOL_P25:
		return "p25", true
	case collectorv1.Protocol_PROTOCOL_DMR:
		return "dmr", true
	case collectorv1.Protocol_PROTOCOL_NXDN48:
		return "nxdn48", true
	case collectorv1.Protocol_PROTOCOL_NXDN96:
		return "nxdn96", true
	case collectorv1.Protocol_PROTOCOL_YSF:
		return "ysf", true
	case collectorv1.Protocol_PROTOCOL_ANALOG:
		return "analog", true
	default:
		return "", false
	}
}

func captureStateToString(s collectorv1.CaptureState) (string, bool) {
	switch s {
	case collectorv1.CaptureState_CAPTURE_STATE_OBSERVING:
		return "observing", true
	case collectorv1.CaptureState_CAPTURE_STATE_COMPLETE:
		return "complete", true
	case collectorv1.CaptureState_CAPTURE_STATE_UNAVAILABLE:
		return "unavailable", true
	default:
		return "", false
	}
}

func collectorStatusToString(s collectorv1.CollectorStatus) (string, bool) {
	switch s {
	case collectorv1.CollectorStatus_COLLECTOR_STATUS_ONLINE:
		return "online", true
	case collectorv1.CollectorStatus_COLLECTOR_STATUS_OFFLINE:
		return "offline", true
	case collectorv1.CollectorStatus_COLLECTOR_STATUS_DEGRADED:
		return "degraded", true
	default:
		return "", false
	}
}

func collectorTypeToString(t collectorv1.CollectorType) (string, bool) {
	switch t {
	case collectorv1.CollectorType_COLLECTOR_TYPE_TRUNK_RECORDER:
		return "trunk_recorder", true
	case collectorv1.CollectorType_COLLECTOR_TYPE_DSD_FME:
		return "dsd_fme", true
	case collectorv1.CollectorType_COLLECTOR_TYPE_CUSTOM:
		return "custom", true
	default:
		return "", false
	}
}

func collectorModeToString(m collectorv1.CollectorMode) (string, bool) {
	switch m {
	case collectorv1.CollectorMode_COLLECTOR_MODE_TRUNK:
		return "trunk", true
	case collectorv1.CollectorMode_COLLECTOR_MODE_MULTICHANNEL:
		return "multichannel", true
	case collectorv1.CollectorMode_COLLECTOR_MODE_SCAN:
		return "scan", true
	case collectorv1.CollectorMode_COLLECTOR_MODE_DIRECT:
		return "direct", true
	default:
		return "", false
	}
}

func channelRoleToString(r collectorv1.ChannelRole) (string, bool) {
	switch r {
	case collectorv1.ChannelRole_CHANNEL_ROLE_CONTROL:
		return "control", true
	case collectorv1.ChannelRole_CHANNEL_ROLE_VOICE:
		return "voice", true
	case collectorv1.ChannelRole_CHANNEL_ROLE_CONVENTIONAL:
		return "conventional", true
	default:
		return "", false
	}
}

func channelStateToString(s collectorv1.ChannelState) (string, bool) {
	switch s {
	case collectorv1.ChannelState_CHANNEL_STATE_RUNNING:
		return "running", true
	case collectorv1.ChannelState_CHANNEL_STATE_OFFLINE:
		return "offline", true
	case collectorv1.ChannelState_CHANNEL_STATE_ERROR:
		return "error", true
	case collectorv1.ChannelState_CHANNEL_STATE_UNKNOWN:
		return "unknown", true
	default:
		return "", false
	}
}

func audioStatusToProto(s string) collectorv1.AudioStatus {
	switch s {
	case "pending":
		return collectorv1.AudioStatus_AUDIO_STATUS_PENDING
	case "done":
		return collectorv1.AudioStatus_AUDIO_STATUS_DONE
	case "dead_air":
		return collectorv1.AudioStatus_AUDIO_STATUS_DEAD_AIR
	case "error":
		return collectorv1.AudioStatus_AUDIO_STATUS_ERROR
	default:
		return collectorv1.AudioStatus_AUDIO_STATUS_UNSPECIFIED
	}
}

func sttStatusToProto(s string) collectorv1.SttStatus {
	switch s {
	case "pending":
		return collectorv1.SttStatus_STT_STATUS_PENDING
	case "done":
		return collectorv1.SttStatus_STT_STATUS_DONE
	case "skipped_dead_air":
		return collectorv1.SttStatus_STT_STATUS_SKIPPED_DEAD_AIR
	case "error":
		return collectorv1.SttStatus_STT_STATUS_ERROR
	default:
		return collectorv1.SttStatus_STT_STATUS_UNSPECIFIED
	}
}

type normalizedSpeaker struct {
	Kind        string
	Value       string
	Alias       string
	AliasSource string
}

func validateSpeaker(sp *collectorv1.Speaker, fieldPrefix string) (*normalizedSpeaker, string, error) {
	if sp == nil {
		return nil, "", nil
	}
	var ns normalizedSpeaker
	switch sp.Kind {
	case collectorv1.SpeakerKind_SPEAKER_KIND_RADIO_ID:
		ns.Kind = "radio_id"
		v := strings.TrimSpace(sp.Value)
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 || n > math.MaxInt64 {
			return nil, fieldPrefix + ".value", fmt.Errorf("radio_id must be a positive decimal integer")
		}
		ns.Value = strconv.FormatInt(n, 10)
	case collectorv1.SpeakerKind_SPEAKER_KIND_CALLSIGN:
		ns.Kind = "callsign"
		v := strings.ToUpper(strings.TrimSpace(sp.Value))
		if !callsignRe.MatchString(v) {
			return nil, fieldPrefix + ".value", fmt.Errorf("invalid callsign %q", sp.Value)
		}
		ns.Value = v
	default:
		return nil, fieldPrefix + ".kind", fmt.Errorf("speaker kind is required")
	}

	if sp.Alias != nil {
		alias := strings.TrimSpace(*sp.Alias)
		if alias == "" || len(alias) > 1024 {
			return nil, fieldPrefix + ".alias", fmt.Errorf("alias must be 1..1024 bytes when present")
		}
		ns.Alias = alias
		switch sp.AliasSource {
		case collectorv1.AliasSource_ALIAS_SOURCE_OTA:
			ns.AliasSource = "ota"
		case collectorv1.AliasSource_ALIAS_SOURCE_COLLECTOR:
			ns.AliasSource = "collector"
		default:
			return nil, fieldPrefix + ".alias_source", fmt.Errorf("alias_source must be ota or collector when alias is set")
		}
	} else if sp.AliasSource != collectorv1.AliasSource_ALIAS_SOURCE_UNSPECIFIED {
		return nil, fieldPrefix + ".alias_source", fmt.Errorf("alias_source set without alias")
	}
	return &ns, "", nil
}

func validateProtocolFields(protocol string, colorCode, ran, dgID, timeslot *int32, prefix string) (string, error) {
	if colorCode != nil {
		if protocol != "dmr" {
			return prefix + ".color_code", fmt.Errorf("color_code is only valid for dmr")
		}
		if *colorCode < 0 || *colorCode > 15 {
			return prefix + ".color_code", fmt.Errorf("color_code must be 0..15")
		}
	}
	if ran != nil {
		if protocol != "nxdn48" && protocol != "nxdn96" {
			return prefix + ".ran", fmt.Errorf("ran is only valid for nxdn48/nxdn96")
		}
		if *ran < 0 || *ran > 63 {
			return prefix + ".ran", fmt.Errorf("ran must be 0..63")
		}
	}
	if dgID != nil {
		if protocol != "ysf" {
			return prefix + ".dg_id", fmt.Errorf("dg_id is only valid for ysf")
		}
		if *dgID < 0 || *dgID > 127 {
			return prefix + ".dg_id", fmt.Errorf("dg_id must be 0..127")
		}
	}
	if timeslot != nil {
		if protocol != "dmr" && protocol != "p25" {
			return prefix + ".timeslot", fmt.Errorf("timeslot is only valid for dmr/p25")
		}
		if *timeslot != 1 && *timeslot != 2 {
			return prefix + ".timeslot", fmt.Errorf("timeslot must be 1 or 2")
		}
	}
	return "", nil
}

func validateUUID(s string) (uuid.UUID, error) {
	return uuid.Parse(strings.TrimSpace(s))
}

func computeCallFingerprint(bc *collectorv1.BeginCall) []byte {
	h := sha256.New()
	writeStr := func(s string) {
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(s)))
		h.Write(l[:])
		h.Write([]byte(s))
	}
	writeI64 := func(v int64) {
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(v))
		h.Write(b[:])
	}
	writeOptI64 := func(p *int64) {
		if p == nil {
			h.Write([]byte{0})
			return
		}
		h.Write([]byte{1})
		writeI64(*p)
	}
	writeOptI32 := func(p *int32) {
		if p == nil {
			h.Write([]byte{0})
			return
		}
		h.Write([]byte{1})
		writeI64(int64(*p))
	}
	writeSpeaker := func(sp *collectorv1.Speaker) {
		if sp == nil {
			h.Write([]byte{0})
			return
		}
		h.Write([]byte{1})
		writeI64(int64(sp.Kind))
		writeStr(strings.TrimSpace(sp.Value))
		if sp.Alias != nil {
			h.Write([]byte{1})
			writeStr(strings.TrimSpace(*sp.Alias))
			writeI64(int64(sp.AliasSource))
		} else {
			h.Write([]byte{0})
		}
	}

	m := bc.Meta
	writeStr(bc.TransmissionId)
	writeI64(bc.AudioSizeBytes)
	h.Write(bc.AudioSha256)
	writeStr(m.SystemSlug)
	writeI64(int64(m.Protocol))
	writeStr(m.SiteSlug)
	writeI64(m.StartedAt.AsTime().UTC().UnixNano())
	writeI64(m.EndedAt.AsTime().UTC().UnixNano())
	writeI64(m.FreqHz)
	writeI64(int64(m.TalkgroupNum))
	writeStr(m.ChannelKey)
	writeStr(m.AlphaTag)
	writeStr(m.Description)
	writeStr(m.Category)
	writeSpeaker(m.Speaker)
	writeI64(int64(len(m.Turns)))
	for _, t := range m.Turns {
		writeI64(int64(t.TurnIdx))
		writeSpeaker(t.Speaker)
		writeI64(int64(t.StartMs))
		writeI64(int64(t.EndMs))
	}
	writeOptI64(m.ExternalCallNum)
	writeI64(int64(m.FreqErrorHz))
	if m.Emergency {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}
	writeOptI32(m.ColorCode)
	writeOptI32(m.Ran)
	writeOptI32(m.DgId)
	writeOptI32(m.Timeslot)

	return h.Sum(nil)
}

func computeEventFingerprint(ev *collectorv1.EventSnapshot) []byte {
	h := sha256.New()
	writeStr := func(s string) {
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(s)))
		h.Write(l[:])
		h.Write([]byte(s))
	}
	writeI64 := func(v int64) {
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(v))
		h.Write(b[:])
	}
	writeBool := func(b bool) {
		if b {
			h.Write([]byte{1})
		} else {
			h.Write([]byte{0})
		}
	}
	writeOptI64 := func(p *int64) {
		if p == nil {
			h.Write([]byte{0})
			return
		}
		h.Write([]byte{1})
		writeI64(*p)
	}
	writeOptI32 := func(p *int32) {
		if p == nil {
			h.Write([]byte{0})
			return
		}
		h.Write([]byte{1})
		writeI64(int64(*p))
	}

	writeStr(ev.TransmissionId)
	writeI64(ev.Revision)
	writeStr(ev.SystemSlug)
	writeI64(int64(ev.Protocol))
	writeStr(ev.SiteSlug)
	writeI64(int64(ev.TalkgroupNum))
	writeStr(ev.ChannelKey)
	writeI64(ev.OccurredAt.AsTime().UTC().UnixNano())
	writeI64(ev.FreqHz)
	writeBool(ev.InWindow)
	writeBool(ev.ClearObserved)
	writeBool(ev.EncryptedObserved)
	writeBool(ev.RecordingExpected)
	writeI64(int64(ev.CaptureState))
	if ev.EndedAt != nil {
		h.Write([]byte{1})
		writeI64(ev.EndedAt.AsTime().UTC().UnixNano())
	} else {
		h.Write([]byte{0})
	}
	if ev.Speaker != nil {
		h.Write([]byte{1})
		writeI64(int64(ev.Speaker.Kind))
		writeStr(strings.TrimSpace(ev.Speaker.Value))
		if ev.Speaker.Alias != nil {
			h.Write([]byte{1})
			writeStr(strings.TrimSpace(*ev.Speaker.Alias))
			writeI64(int64(ev.Speaker.AliasSource))
		} else {
			h.Write([]byte{0})
		}
	} else {
		h.Write([]byte{0})
	}
	writeOptI64(ev.ExternalCallNum)
	writeOptI32(ev.ColorCode)
	writeOptI32(ev.Ran)
	writeOptI32(ev.DgId)
	writeOptI32(ev.Timeslot)
	writeStr(ev.EncryptionAlg)
	writeStr(ev.EncryptionKeyId)

	return h.Sum(nil)
}

func aliasPrecedence(src string) int {
	switch src {
	case "manual":
		return 4
	case "ota":
		return 3
	case "collector":
		return 2
	case "auto":
		return 1
	default:
		return 0
	}
}
