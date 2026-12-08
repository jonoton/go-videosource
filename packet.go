package videosource

import (
	"strings"
	"time"
)

// VideoStreamParams describes the compressed video stream codec parameters
// extracted from the demuxer for zero-reencode packet passthrough (remuxing).
type VideoStreamParams struct {
	CodecID     int
	CodecName   string
	Width       int
	Height      int
	PixelFormat int
	Profile     int
	Level       int
	BitRate     int64
	TimeBaseNum int
	TimeBaseDen int
	FPSNum      int
	FPSDen      int
	ExtraData   []byte
}

// IsValid reports whether these stream parameters can be used to configure a passthrough muxer.
func (p VideoStreamParams) IsValid() bool {
	return p.CodecID > 0 && p.Width > 0 && p.Height > 0
}

// Clone returns a deep copy of VideoStreamParams.
func (p VideoStreamParams) Clone() VideoStreamParams {
	out := p
	if len(p.ExtraData) > 0 {
		out.ExtraData = make([]byte, len(p.ExtraData))
		copy(out.ExtraData, p.ExtraData)
	}
	return out
}

// FPS returns the approximate frame rate (rounded, minimum 1 when valid) or 0 if unknown.
func (p VideoStreamParams) FPS() int {
	if p.FPSNum <= 0 || p.FPSDen <= 0 {
		return 0
	}
	fps := (p.FPSNum + p.FPSDen/2) / p.FPSDen
	if fps < 1 {
		fps = 1
	}
	return fps
}

// CanRemuxTo reports whether the source video codec can be cleanly stream-copied
// into the given container file extension (e.g. "mp4", "mkv", "mov").
func (p VideoStreamParams) CanRemuxTo(fileType string) bool {
	if !p.IsValid() {
		return false
	}
	codec := strings.ToLower(strings.TrimSpace(p.CodecName))
	ext := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(fileType), "."))
	switch ext {
	case "mp4", "m4v", "mov":
		switch codec {
		case "h264", "hevc", "h265", "mpeg4", "mjpeg", "av1":
			return true
		default:
			return false
		}
	case "mkv", "matroska", "ts", "mts":
		switch codec {
		case "h264", "hevc", "h265", "mpeg4", "mjpeg", "av1", "vp8", "vp9":
			return true
		default:
			return false
		}
	default:
		return false
	}
}

// VideoPacket holds a single compressed video packet emitted directly by the demuxer,
// synchronized to the same stream PTS clock as Image and AudioChunk.
type VideoPacket struct {
	Seq         uint64
	Data        []byte
	PTS         time.Duration
	DTS         time.Duration
	Duration    time.Duration
	IsKeyframe  bool
	CreatedTime time.Time
}

// Clone returns a deep copy of VideoPacket.
func (p VideoPacket) Clone() VideoPacket {
	out := p
	if len(p.Data) > 0 {
		out.Data = make([]byte, len(p.Data))
		copy(out.Data, p.Data)
	}
	return out
}

// PacketVideoSource is optionally implemented by VideoSource implementations
// that can emit compressed video packets alongside decoded frames for stream-copy recording.
type PacketVideoSource interface {
	VideoSource
	SetPacketPassthroughEnabled(enabled bool)
	IsPacketPassthroughEnabled() bool
	HasVideoPackets() bool
	VideoStreamParams() VideoStreamParams
	SetVideoPacketHandler(handler func(VideoPacket))
}

// DecodeThrottleSource is optionally implemented by VideoSource implementations
// that can throttle YUV-to-BGR decode conversion independently of compressed packet emission.
type DecodeThrottleSource interface {
	SetMaxDecodeFps(fps int)
}
