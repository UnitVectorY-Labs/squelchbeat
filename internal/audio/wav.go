package audio

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

const MaxWAVDurationMs = 10 * 60 * 1000 // 10 minutes

// WAVInfo describes a validated PCM16 WAV file.
type WAVInfo struct {
	SampleRate  uint32
	Channels    uint16
	NumSamples  int // frames per channel
	DurationMs  int
	DataOffset  int
	DataSize    int
}

// WAVData holds decoded mono PCM16 samples.
type WAVData struct {
	SampleRate uint32
	Samples    []int16
}

// AllowedSampleRate returns true for sample rates accepted by the ingestion contract.
func AllowedSampleRate(sr uint32) bool {
	switch sr {
	case 8000, 16000, 24000, 48000:
		return true
	default:
		return false
	}
}

// ValidatePCM16WAV strictly validates a RIFF/WAVE signed 16-bit LE PCM file
// per docs/INGESTION.md (1-2 channels, 8/16/24/48 kHz, non-empty, <= 10 min, consistent sizes).
func ValidatePCM16WAV(b []byte) (WAVInfo, error) {
	if len(b) < 44 {
		return WAVInfo{}, errors.New("wav too short")
	}
	if string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return WAVInfo{}, errors.New("not a valid RIFF WAVE header")
	}
	riffSize := int(binary.LittleEndian.Uint32(b[4:8]))
	if riffSize+8 > len(b) {
		return WAVInfo{}, fmt.Errorf("truncated RIFF size: header=%d actual=%d", riffSize+8, len(b))
	}

	var hasFmt, hasData bool
	var audioFmt, channels, blockAlign, bitsPerSmp uint16
	var sampleRate uint32
	var dataOffset, dataSize int

	off := 12
	limit := riffSize + 8
	for off+8 <= limit {
		chunkID := string(b[off : off+4])
		chunkSize := int(binary.LittleEndian.Uint32(b[off+4 : off+8]))
		off += 8
		if chunkSize < 0 || off+chunkSize > limit {
			return WAVInfo{}, fmt.Errorf("wav chunk %q size %d exceeds file bounds", chunkID, chunkSize)
		}
		switch chunkID {
		case "fmt ":
			if chunkSize < 16 {
				return WAVInfo{}, errors.New("short fmt chunk")
			}
			audioFmt = binary.LittleEndian.Uint16(b[off : off+2])
			channels = binary.LittleEndian.Uint16(b[off+2 : off+4])
			sampleRate = binary.LittleEndian.Uint32(b[off+4 : off+8])
			blockAlign = binary.LittleEndian.Uint16(b[off+12 : off+14])
			bitsPerSmp = binary.LittleEndian.Uint16(b[off+14 : off+16])
			hasFmt = true
		case "data":
			dataOffset = off
			dataSize = chunkSize
			hasData = true
		}
		off += chunkSize
		if chunkSize%2 == 1 {
			off++
		}
	}

	if !hasFmt || !hasData {
		return WAVInfo{}, errors.New("missing fmt or data chunk")
	}
	if audioFmt != 1 {
		return WAVInfo{}, fmt.Errorf("unsupported wav audio format %d (must be PCM=1)", audioFmt)
	}
	if bitsPerSmp != 16 {
		return WAVInfo{}, fmt.Errorf("unsupported bits per sample %d (must be 16)", bitsPerSmp)
	}
	if channels != 1 && channels != 2 {
		return WAVInfo{}, fmt.Errorf("unsupported channel count %d (must be 1 or 2)", channels)
	}
	if !AllowedSampleRate(sampleRate) {
		return WAVInfo{}, fmt.Errorf("unsupported sample rate %d Hz (allowed: 8000, 16000, 24000, 48000)", sampleRate)
	}
	expectedAlign := channels * 2
	if blockAlign != expectedAlign {
		return WAVInfo{}, fmt.Errorf("invalid block align %d (expected %d)", blockAlign, expectedAlign)
	}
	if dataSize == 0 {
		return WAVInfo{}, errors.New("empty wav sample data")
	}
	if dataSize%int(expectedAlign) != 0 {
		return WAVInfo{}, fmt.Errorf("data size %d is not a multiple of frame size %d", dataSize, expectedAlign)
	}

	numSamples := dataSize / int(expectedAlign)
	durationMs := int(math.Round(float64(numSamples) * 1000.0 / float64(sampleRate)))
	if durationMs <= 0 {
		durationMs = 1
	}
	if durationMs > MaxWAVDurationMs {
		return WAVInfo{}, fmt.Errorf("wav duration %d ms exceeds maximum %d ms", durationMs, MaxWAVDurationMs)
	}

	return WAVInfo{
		SampleRate: sampleRate,
		Channels:   channels,
		NumSamples: numSamples,
		DurationMs: durationMs,
		DataOffset: dataOffset,
		DataSize:   dataSize,
	}, nil
}

// DecodePCM16WAV validates and decodes a PCM16 WAV into mono samples (stereo mixed to mono).
func DecodePCM16WAV(b []byte) (*WAVData, WAVInfo, error) {
	info, err := ValidatePCM16WAV(b)
	if err != nil {
		return nil, WAVInfo{}, err
	}
	data := b[info.DataOffset : info.DataOffset+info.DataSize]
	samples := make([]int16, info.NumSamples)
	ch := int(info.Channels)
	if ch == 1 {
		for i := 0; i < info.NumSamples; i++ {
			samples[i] = int16(binary.LittleEndian.Uint16(data[i*2 : i*2+2]))
		}
	} else {
		for i := 0; i < info.NumSamples; i++ {
			l := int32(int16(binary.LittleEndian.Uint16(data[i*4 : i*4+2])))
			r := int32(int16(binary.LittleEndian.Uint16(data[i*4+2 : i*4+4])))
			samples[i] = int16((l + r) / 2)
		}
	}
	return &WAVData{
		SampleRate: info.SampleRate,
		Samples:    samples,
	}, info, nil
}

// EncodePCM16WAV encodes mono PCM16 LE samples into a RIFF/WAVE byte slice.
func EncodePCM16WAV(sampleRate uint32, samples []int16) []byte {
	dataLen := uint32(len(samples) * 2)
	buf := make([]byte, 44+dataLen)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], 36+dataLen)
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)
	binary.LittleEndian.PutUint16(buf[22:24], 1)
	binary.LittleEndian.PutUint32(buf[24:28], sampleRate)
	binary.LittleEndian.PutUint32(buf[28:32], sampleRate*2)
	binary.LittleEndian.PutUint16(buf[32:34], 2)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], dataLen)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(buf[44+i*2:44+i*2+2], uint16(s))
	}
	return buf
}
