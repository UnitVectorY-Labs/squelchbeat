package audio

import (
	"math"
	"testing"
)

func makeSineSamples(sampleRate uint32, durationMs int, freqHz float64, amp float64) []int16 {
	n := int(math.Round(float64(sampleRate) * float64(durationMs) / 1000.0))
	out := make([]int16, n)
	for i := 0; i < n; i++ {
		v := amp * math.Sin(2*math.Pi*freqHz*float64(i)/float64(sampleRate))
		out[i] = int16(v * 32767)
	}
	return out
}

func TestValidateAndDecodePCM16WAV(t *testing.T) {
	samples := makeSineSamples(16000, 1000, 440, 0.4)
	wav := EncodePCM16WAV(16000, samples)

	info, err := ValidatePCM16WAV(wav)
	if err != nil {
		t.Fatalf("ValidatePCM16WAV failed: %v", err)
	}
	if info.SampleRate != 16000 || info.Channels != 1 || info.DurationMs != 1000 {
		t.Fatalf("unexpected info: %+v", info)
	}

	dec, _, err := DecodePCM16WAV(wav)
	if err != nil {
		t.Fatalf("DecodePCM16WAV failed: %v", err)
	}
	if len(dec.Samples) != len(samples) {
		t.Fatalf("decoded sample count %d != %d", len(dec.Samples), len(samples))
	}
}

func TestValidatePCM16WAVRejectsInvalid(t *testing.T) {
	if _, err := ValidatePCM16WAV([]byte("not a wav")); err == nil {
		t.Fatal("expected error for invalid header")
	}
	// Unsupported sample rate (11025 Hz)
	badSR := EncodePCM16WAV(11025, makeSineSamples(11025, 200, 440, 0.2))
	if _, err := ValidatePCM16WAV(badSR); err == nil {
		t.Fatal("expected error for unsupported sample rate")
	}
	// Empty data
	empty := EncodePCM16WAV(16000, nil)
	if _, err := ValidatePCM16WAV(empty); err == nil {
		t.Fatal("expected error for empty wav data")
	}
	// Truncated file
	good := EncodePCM16WAV(16000, makeSineSamples(16000, 200, 440, 0.2))
	if _, err := ValidatePCM16WAV(good[:len(good)-10]); err == nil {
		t.Fatal("expected error for truncated wav")
	}
}
