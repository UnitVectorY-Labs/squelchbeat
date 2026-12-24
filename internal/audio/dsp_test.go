package audio

import (
	"testing"
)

func TestCropAndConditionSpeechAndDeadAir(t *testing.T) {
	const sr uint32 = 16000
	// Build 1s silence + 1s speech-like 500 Hz tone + 1s silence.
	silence := make([]int16, sr)
	tone := makeSineSamples(sr, 1000, 500, 0.25)
	combined := make([]int16, 0, len(silence)*2+len(tone))
	combined = append(combined, silence...)
	combined = append(combined, tone...)
	combined = append(combined, silence...)

	res, out := CropAndCondition(sr, combined, CallMinCroppedMs)
	if res.IsDeadAir {
		t.Fatalf("expected playable audio, got dead air: %+v", res)
	}
	if res.SpeechSegments != 1 {
		t.Fatalf("expected 1 speech segment, got %d", res.SpeechSegments)
	}
	if res.DeadAirRemovedMs < 500 {
		t.Fatalf("expected significant dead air removed, got %d ms", res.DeadAirRemovedMs)
	}
	if len(out) == 0 {
		t.Fatal("expected non-empty conditioned output")
	}

	// Pure silence must be flagged dead air.
	deadRes, deadOut := CropAndCondition(sr, make([]int16, sr*2), CallMinCroppedMs)
	if !deadRes.IsDeadAir || len(deadOut) != 0 {
		t.Fatalf("expected pure silence to be dead air, got %+v len=%d", deadRes, len(deadOut))
	}
}

func TestSliceAndConditionMultiTurn(t *testing.T) {
	const sr uint32 = 8000
	tone := makeSineSamples(sr, 600, 600, 0.2)
	silence := make([]int16, sr) // 1s silence
	samples := append(append([]int16{}, tone...), silence...)
	wav := &WAVData{SampleRate: sr, Samples: samples}

	r0, out0 := SliceAndCondition(wav, 0, 600, TurnMinCroppedMs)
	if r0.IsDeadAir || len(out0) == 0 {
		t.Fatalf("expected turn 0 playable, got %+v", r0)
	}

	r1, out1 := SliceAndCondition(wav, 600, 1600, TurnMinCroppedMs)
	if !r1.IsDeadAir || len(out1) != 0 {
		t.Fatalf("expected turn 1 dead air, got %+v", r1)
	}
}
