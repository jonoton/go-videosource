package videosource

import "time"

const (
	// DefaultAudioSampleRate is the fallback normalized audio sample rate in Hz.
	DefaultAudioSampleRate = 48000
	// DefaultAudioChannels is the fallback normalized audio channel count.
	DefaultAudioChannels = 1
)

// AudioFormat describes normalized signed 16-bit little-endian interleaved PCM audio parameters.
type AudioFormat struct {
	SampleRate int
	Channels   int
}

// IsValid returns true if the audio format has valid sample rate and channel count.
func (f AudioFormat) IsValid() bool {
	return f.SampleRate > 0 && f.Channels > 0
}

// BytesPerSample returns bytes per single multi-channel sample frame (2 bytes per int16 channel).
func (f AudioFormat) BytesPerSample() int {
	return f.Channels * 2
}

// NormalizeAudioSampleRate maps arbitrary camera audio sample rates (e.g., 8000 Hz G.711)
// to a standard rate widely supported by AAC encoders and browser Web Audio APIs.
func NormalizeAudioSampleRate(rate int) int {
	switch {
	case rate <= 0:
		return DefaultAudioSampleRate
	case rate <= 16000:
		return 16000
	case rate <= 24000:
		return 24000
	case rate <= 32000:
		return 32000
	case rate <= 44100:
		return 44100
	default:
		return 48000
	}
}

// NormalizeAudioChannels clamps channel count to mono (1) or stereo (2).
func NormalizeAudioChannels(channels int) int {
	if channels <= 1 {
		return 1
	}
	return 2
}

// AudioChunk contains a chunk of normalized signed 16-bit little-endian PCM audio
// synchronized to the same stream PTS clock as Image.
type AudioChunk struct {
	Data        []byte
	SampleRate  int
	Channels    int
	PTS         time.Duration
	Duration    time.Duration
	CreatedTime time.Time
}

// Format returns the AudioFormat of this chunk.
func (c AudioChunk) Format() AudioFormat {
	return AudioFormat{
		SampleRate: c.SampleRate,
		Channels:   c.Channels,
	}
}

// NumSamples returns the number of PCM sample frames (per channel) in this chunk.
func (c AudioChunk) NumSamples() int {
	bps := c.Channels * 2
	if bps <= 0 {
		return 0
	}
	return len(c.Data) / bps
}

// EndPTS returns the end presentation timestamp of this chunk.
func (c AudioChunk) EndPTS() time.Duration {
	return c.PTS + c.Duration
}

// Clone returns a deep copy of the AudioChunk.
func (c AudioChunk) Clone() AudioChunk {
	out := c
	if len(c.Data) > 0 {
		out.Data = make([]byte, len(c.Data))
		copy(out.Data, c.Data)
	}
	return out
}

// TrimBefore returns a new AudioChunk with samples strictly before targetPTS removed.
// If the entire chunk precedes targetPTS, ok is false.
func (c AudioChunk) TrimBefore(targetPTS time.Duration) (trimmed AudioChunk, ok bool) {
	if len(c.Data) == 0 || c.SampleRate <= 0 || c.Channels <= 0 {
		return AudioChunk{}, false
	}
	if c.EndPTS() <= targetPTS {
		return AudioChunk{}, false
	}
	if c.PTS >= targetPTS {
		return c.Clone(), true
	}
	skipDur := targetPTS - c.PTS
	skipSamples := int((skipDur.Nanoseconds() * int64(c.SampleRate)) / int64(time.Second))
	totalSamples := c.NumSamples()
	if skipSamples <= 0 {
		return c.Clone(), true
	}
	if skipSamples >= totalSamples {
		return AudioChunk{}, false
	}
	bps := c.Channels * 2
	byteOffset := skipSamples * bps
	remSamples := totalSamples - skipSamples
	remData := make([]byte, len(c.Data)-byteOffset)
	copy(remData, c.Data[byteOffset:])
	actualSkipDur := time.Duration(int64(skipSamples) * int64(time.Second) / int64(c.SampleRate))
	remDur := time.Duration(int64(remSamples) * int64(time.Second) / int64(c.SampleRate))
	return AudioChunk{
		Data:        remData,
		SampleRate:  c.SampleRate,
		Channels:    c.Channels,
		PTS:         c.PTS + actualSkipDur,
		Duration:    remDur,
		CreatedTime: c.CreatedTime.Add(actualSkipDur),
	}, true
}

// AudioVideoSource is optionally implemented by VideoSource implementations
// that can demux synchronized audio alongside video from a single connection.
type AudioVideoSource interface {
	VideoSource
	SetAudioEnabled(enabled bool)
	IsAudioEnabled() bool
	HasAudio() bool
	AudioFormat() AudioFormat
	SetAudioHandler(handler func(AudioChunk))
}

// TrimAfter returns a new AudioChunk with samples at or after targetPTS removed.
// If the entire chunk starts at or after targetPTS, ok is false.
func (c AudioChunk) TrimAfter(targetPTS time.Duration) (trimmed AudioChunk, ok bool) {
	if len(c.Data) == 0 || c.SampleRate <= 0 || c.Channels <= 0 {
		return AudioChunk{}, false
	}
	if c.PTS >= targetPTS {
		return AudioChunk{}, false
	}
	if c.EndPTS() <= targetPTS {
		return c.Clone(), true
	}
	keepDur := targetPTS - c.PTS
	keepSamples := int((keepDur.Nanoseconds() * int64(c.SampleRate)) / int64(time.Second))
	totalSamples := c.NumSamples()
	if keepSamples <= 0 {
		return AudioChunk{}, false
	}
	if keepSamples >= totalSamples {
		return c.Clone(), true
	}
	bps := c.Channels * 2
	byteLen := keepSamples * bps
	keepData := make([]byte, byteLen)
	copy(keepData, c.Data[:byteLen])
	actualDur := time.Duration(int64(keepSamples) * int64(time.Second) / int64(c.SampleRate))
	return AudioChunk{
		Data:        keepData,
		SampleRate:  c.SampleRate,
		Channels:    c.Channels,
		PTS:         c.PTS,
		Duration:    actualDur,
		CreatedTime: c.CreatedTime,
	}, true
}
