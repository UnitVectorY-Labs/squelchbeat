package audio

import (
	"math"
	"sort"
)

// DSPVersion identifies the deterministic audio cropping and conditioning algorithm.
const DSPVersion = "v1-rms-hpf76-norm16"

const (
	CallMinCroppedMs = 250
	TurnMinCroppedMs = 200
)

// CropResult holds deterministic DSP metrics for a call or turn.
type CropResult struct {
	SampleRate        int
	RawDurationMs     int
	CroppedDurationMs int
	DeadAirRemovedMs  int
	SpeechSegments    int
	RmsDB             float64
	PeakDB            float64
	IsDeadAir         bool
	DSPVersion        string
}

// SliceAndCondition slices half-open [startMs, endMs) from raw mono samples and runs DSP.
func SliceAndCondition(wav *WAVData, startMs, endMs, minCroppedMs int) (CropResult, []int16) {
	n := len(wav.Samples)
	s0 := int(math.Round(float64(startMs) * float64(wav.SampleRate) / 1000.0))
	s1 := int(math.Round(float64(endMs) * float64(wav.SampleRate) / 1000.0))
	if s0 < 0 {
		s0 = 0
	}
	if s1 > n {
		s1 = n
	}
	if s0 >= s1 || s0 >= n {
		return CropResult{
			SampleRate: int(wav.SampleRate),
			IsDeadAir:  true,
			RmsDB:      -96,
			PeakDB:     -96,
			DSPVersion: DSPVersion,
		}, nil
	}
	return CropAndCondition(wav.SampleRate, wav.Samples[s0:s1], minCroppedMs)
}

// CropAndCondition performs deterministic dead-air cropping and voice conditioning per docs/PROCESSING.md.
func CropAndCondition(sampleRate uint32, samples []int16, minCroppedMs int) (CropResult, []int16) {
	res := CropResult{
		SampleRate: int(sampleRate),
		DSPVersion: DSPVersion,
	}
	n := len(samples)
	if n == 0 || sampleRate == 0 {
		res.IsDeadAir = true
		res.RmsDB = -96
		res.PeakDB = -96
		return res, nil
	}
	res.RawDurationMs = int(math.Round(float64(n) * 1000.0 / float64(sampleRate)))

	// Measure raw input RMS and peak dBFS.
	var sumSq float64
	var peak int32
	for _, s := range samples {
		v := float64(s) / 32768.0
		sumSq += v * v
		av := int32(s)
		if av < 0 {
			av = -av
		}
		if av > peak {
			peak = av
		}
	}
	res.RmsDB = linearToDB(math.Sqrt(sumSq / float64(n)))
	res.PeakDB = linearToDB(float64(peak) / 32768.0)

	// 20 ms frame analysis.
	frameLen := int(sampleRate) / 50
	if frameLen < 1 {
		frameLen = 1
	}
	numFrames := (n + frameLen - 1) / frameLen
	frameRMS := make([]float64, numFrames)
	for f := 0; f < numFrames; f++ {
		start := f * frameLen
		end := start + frameLen
		if end > n {
			end = n
		}
		var fs float64
		for i := start; i < end; i++ {
			v := float64(samples[i]) / 32768.0
			fs += v * v
		}
		frameRMS[f] = math.Sqrt(fs / float64(end-start))
	}

	// 5th percentile RMS noise floor.
	sorted := make([]float64, numFrames)
	copy(sorted, frameRMS)
	sort.Float64s(sorted)
	noiseFloor := sorted[int(float64(numFrames-1)*0.05)]

	// Energy threshold: min(0.020, max(0.008, noiseFloor * 2.2))
	thresh := math.Min(0.020, math.Max(0.008, noiseFloor*2.2))

	active := make([]bool, numFrames)
	anyActive := false
	for f := 0; f < numFrames; f++ {
		if frameRMS[f] >= thresh {
			active[f] = true
			anyActive = true
		}
	}
	if !anyActive {
		res.IsDeadAir = true
		res.DeadAirRemovedMs = res.RawDurationMs
		return res, nil
	}

	// Pad 360 ms before (18 frames), 460 ms after (23 frames).
	const prePadFrames = 18
	const postPadFrames = 23
	const maxBridgeGapFrames = 30 // 600 ms

	padded := make([]bool, numFrames)
	for f := 0; f < numFrames; f++ {
		if !active[f] {
			continue
		}
		lo := max(0, f-prePadFrames)
		hi := min(numFrames-1, f+postPadFrames)
		for j := lo; j <= hi; j++ {
			padded[j] = true
		}
	}

	type seg struct{ start, end int }
	var rawSegs []seg
	inSeg := false
	segStart := 0
	for f := 0; f < numFrames; f++ {
		if padded[f] && !inSeg {
			inSeg = true
			segStart = f
		} else if !padded[f] && inSeg {
			rawSegs = append(rawSegs, seg{segStart, f})
			inSeg = false
		}
	}
	if inSeg {
		rawSegs = append(rawSegs, seg{segStart, numFrames})
	}

	// Bridge gaps <= 600 ms.
	var merged []seg
	for _, s := range rawSegs {
		if len(merged) > 0 && s.start-merged[len(merged)-1].end <= maxBridgeGapFrames {
			merged[len(merged)-1].end = s.end
		} else {
			merged = append(merged, s)
		}
	}

	// Splice regions with 150 ms silence separators and 5 ms cosine edge fades.
	sepSamples := int(sampleRate) * 150 / 1000
	fadeSamples := int(sampleRate) * 5 / 1000
	var out []int16
	for idx, s := range merged {
		if idx > 0 && sepSamples > 0 {
			out = append(out, make([]int16, sepSamples)...)
		}
		s0 := s.start * frameLen
		s1 := min(n, s.end*frameLen)
		if s0 >= s1 {
			continue
		}
		chunk := make([]int16, s1-s0)
		copy(chunk, samples[s0:s1])
		applyCosineFades(chunk, fadeSamples)
		out = append(out, chunk...)
	}

	croppedMs := int(math.Round(float64(len(out)) * 1000.0 / float64(sampleRate)))
	res.SpeechSegments = len(merged)
	res.CroppedDurationMs = croppedMs
	res.DeadAirRemovedMs = max(0, res.RawDurationMs-croppedMs)

	if croppedMs < minCroppedMs {
		res.IsDeadAir = true
		res.CroppedDurationMs = 0
		res.DeadAirRemovedMs = res.RawDurationMs
		return res, nil
	}

	conditioned := conditionVoice(sampleRate, out)
	return res, conditioned
}

func applyCosineFades(samples []int16, fadeLen int) {
	if fadeLen <= 1 || len(samples) < 2 {
		return
	}
	fl := min(fadeLen, len(samples)/2)
	for i := 0; i < fl; i++ {
		gain := 0.5 * (1.0 - math.Cos(math.Pi*float64(i)/float64(fl)))
		samples[i] = int16(math.Round(float64(samples[i]) * gain))
		j := len(samples) - 1 - i
		samples[j] = int16(math.Round(float64(samples[j]) * gain))
	}
}

// conditionVoice applies a sample-rate-derived ~76 Hz DC-blocking high-pass filter,
// RMS normalization toward -16 dBFS (gain clamped to 0.5..3.0), and soft limiting above +-0.85.
func conditionVoice(sampleRate uint32, samples []int16) []int16 {
	if len(samples) == 0 {
		return samples
	}
	// First-order HPF: y[n] = alpha * (y[n-1] + x[n] - x[n-1])
	// Cutoff ~76 Hz => alpha = 1 / (1 + 2*pi*76 / fs)
	alpha := 1.0 / (1.0 + (2.0*math.Pi*76.0)/float64(sampleRate))

	buf := make([]float64, len(samples))
	var prevX, prevY float64
	var sumSq float64
	for i, s := range samples {
		x := float64(s) / 32768.0
		y := alpha * (prevY + x - prevX)
		prevX = x
		prevY = y
		buf[i] = y
		sumSq += y * y
	}

	rms := math.Sqrt(sumSq / float64(len(buf)))
	const targetRMS = 0.15848931924611134 // -16 dBFS
	gain := 1.0
	if rms > 1e-6 {
		gain = targetRMS / rms
		if gain < 0.5 {
			gain = 0.5
		} else if gain > 3.0 {
			gain = 3.0
		}
	}

	out := make([]int16, len(buf))
	const limitKnee = 0.85
	for i, v := range buf {
		v *= gain
		// Smooth soft limiter above +-0.85
		av := math.Abs(v)
		if av > limitKnee {
			excess := (av - limitKnee) / (1.0 - limitKnee)
			shaped := limitKnee + (1.0-limitKnee)*math.Tanh(excess)
			if v < 0 {
				v = -shaped
			} else {
				v = shaped
			}
		}
		if v > 1.0 {
			v = 1.0
		} else if v < -1.0 {
			v = -1.0
		}
		out[i] = int16(math.Round(v * 32767.0))
	}
	return out
}

func linearToDB(v float64) float64 {
	if v <= 1e-5 {
		return -96.0
	}
	db := 20.0 * math.Log10(v)
	if db < -96.0 {
		return -96.0
	}
	return db
}
