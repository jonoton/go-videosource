package videosource

/*
#cgo pkg-config: libavformat libavcodec libavutil libswresample libswscale
#include <stdlib.h>
#include <libavutil/log.h>
#include "av_reader.h"
*/
import "C"

import (
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"gocv.io/x/gocv"
)

var avLogOnce sync.Once

func initAVLogLevel() {
	avLogOnce.Do(func() {
		lvl := strings.ToLower(os.Getenv("OPENCV_FFMPEG_LOGLEVEL"))
		switch lvl {
		case "quiet":
			C.av_log_set_level(C.AV_LOG_QUIET)
		case "panic":
			C.av_log_set_level(C.AV_LOG_PANIC)
		case "fatal":
			C.av_log_set_level(C.AV_LOG_FATAL)
		case "warning", "warn":
			C.av_log_set_level(C.AV_LOG_WARNING)
		case "info":
			C.av_log_set_level(C.AV_LOG_INFO)
		default:
			C.av_log_set_level(C.AV_LOG_ERROR)
		}
	})
}

type avReaderEventType int

const (
	avEventVideo       avReaderEventType = C.AV_READER_EVENT_VIDEO
	avEventAudio       avReaderEventType = C.AV_READER_EVENT_AUDIO
	avEventEOF         avReaderEventType = C.AV_READER_EVENT_EOF
	avEventError       avReaderEventType = C.AV_READER_EVENT_ERROR
	avEventVideoPacket avReaderEventType = C.AV_READER_EVENT_VIDEO_PACKET
)

type avReader struct {
	mu          sync.Mutex
	ptr         *C.av_reader_t
	pktSeq      atomic.Uint64
	closed      bool
	hasAud      bool
	audFmt      AudioFormat
	width       int
	height      int
	videoParams VideoStreamParams
}

func openAVReader(url string, captureOptions string, timeoutMs int, enableAudio bool) (*avReader, error) {
	return openAVReaderEx(url, captureOptions, timeoutMs, enableAudio, false, 0)
}

func openAVReaderEx(url string, captureOptions string, timeoutMs int, enableAudio bool, emitVideoPackets bool, maxDecodeFps int) (*avReader, error) {
	initAVLogLevel()
	cURL := C.CString(url)
	defer C.free(unsafe.Pointer(cURL))

	var cOpts *C.char
	if captureOptions != "" {
		cOpts = C.CString(captureOptions)
		defer C.free(unsafe.Pointer(cOpts))
	}

	var errBuf [256]C.char
	enableAudInt := C.int(0)
	if enableAudio {
		enableAudInt = C.int(1)
	}
	emitPktInt := C.int(0)
	if emitVideoPackets {
		emitPktInt = C.int(1)
	}

	ptr := C.av_reader_open_ex(cURL, cOpts, C.int(timeoutMs), enableAudInt, emitPktInt, C.int(maxDecodeFps), &errBuf[0], C.int(len(errBuf)))
	if ptr == nil {
		msg := C.GoString(&errBuf[0])
		if msg == "" {
			msg = "failed to open AV reader"
		}
		return nil, errors.New(msg)
	}

	var vParams VideoStreamParams
	var cParams C.av_reader_video_params_t
	if C.av_reader_get_video_params(ptr, &cParams) == 0 {
		var extra []byte
		if cParams.extradata != nil && cParams.extradata_size > 0 {
			extra = C.GoBytes(unsafe.Pointer(cParams.extradata), cParams.extradata_size)
		}
		vParams = VideoStreamParams{
			CodecID:     int(cParams.codec_id),
			CodecName:   C.GoString(&cParams.codec_name[0]),
			Width:       int(cParams.width),
			Height:      int(cParams.height),
			PixelFormat: int(cParams.pix_fmt),
			Profile:     int(cParams.profile),
			Level:       int(cParams.level),
			BitRate:     int64(cParams.bit_rate),
			TimeBaseNum: int(cParams.time_base_num),
			TimeBaseDen: int(cParams.time_base_den),
			FPSNum:      int(cParams.fps_num),
			FPSDen:      int(cParams.fps_den),
			ExtraData:   extra,
		}
	}

	r := &avReader{
		ptr:    ptr,
		hasAud: C.av_reader_has_audio(ptr) != 0,
		audFmt: AudioFormat{
			SampleRate: int(C.av_reader_audio_sample_rate(ptr)),
			Channels:   int(C.av_reader_audio_channels(ptr)),
		},
		width:       int(C.av_reader_video_width(ptr)),
		height:      int(C.av_reader_video_height(ptr)),
		videoParams: vParams,
	}
	return r, nil
}

func (r *avReader) HasAudio() bool {
	if r == nil {
		return false
	}
	return r.hasAud
}

func (r *avReader) AudioFormat() AudioFormat {
	if r == nil || !r.hasAud {
		return AudioFormat{}
	}
	return r.audFmt
}

func (r *avReader) VideoStreamParams() VideoStreamParams {
	if r == nil {
		return VideoStreamParams{}
	}
	return r.videoParams.Clone()
}

// Abort signals any blocking C read call to unblock immediately.
func (r *avReader) Abort() {
	if r == nil {
		return
	}
	r.mu.Lock()
	ptr := r.ptr
	r.mu.Unlock()
	if ptr != nil {
		C.av_reader_abort(ptr)
	}
}

func (r *avReader) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.closed || r.ptr == nil {
		r.mu.Unlock()
		return
	}
	r.closed = true
	ptr := r.ptr
	r.ptr = nil
	r.mu.Unlock()

	C.av_reader_abort(ptr)
	C.av_reader_close(ptr)
}

// ReadEvent reads the next decoded video frame, compressed video packet, or audio chunk.
// Callers must serialize calls to ReadEvent and ensure Close is only called after ReadEvent returns.
func (r *avReader) ReadEvent() (evType avReaderEventType, img Image, chunk AudioChunk, pkt VideoPacket) {
	if r == nil {
		return avEventEOF, Image{}, AudioChunk{}, VideoPacket{}
	}
	r.mu.Lock()
	ptr := r.ptr
	closed := r.closed
	r.mu.Unlock()
	if closed || ptr == nil {
		return avEventEOF, Image{}, AudioChunk{}, VideoPacket{}
	}

	var ev C.av_reader_event_t
	code := avReaderEventType(C.av_reader_read_event(ptr, &ev))
	switch code {
	case avEventVideo:
		if ev.data != nil && ev.data_size > 0 && ev.width > 0 && ev.height > 0 {
			mat := gocv.NewMatWithSize(int(ev.height), int(ev.width), gocv.MatTypeCV8UC3)
			if !mat.Empty() {
				dst, err := mat.DataPtrUint8()
				n := int(ev.data_size)
				if err == nil && len(dst) >= n {
					src := unsafe.Slice((*byte)(unsafe.Pointer(ev.data)), n)
					copy(dst[:n], src)
					created := NewImage(mat)
					created.SetPTS(time.Duration(ev.pts_us) * time.Microsecond)
					return avEventVideo, *created, AudioChunk{}, VideoPacket{}
				}
				mat.Close()
			}
		}
		return avEventError, Image{}, AudioChunk{}, VideoPacket{}

	case avEventVideoPacket:
		if ev.data != nil && ev.data_size > 0 {
			raw := C.GoBytes(unsafe.Pointer(ev.data), ev.data_size)
			p := VideoPacket{
				Seq:         r.pktSeq.Add(1),
				Data:        raw,
				PTS:         time.Duration(ev.pts_us) * time.Microsecond,
				DTS:         time.Duration(ev.dts_us) * time.Microsecond,
				Duration:    time.Duration(ev.duration_us) * time.Microsecond,
				IsKeyframe:  ev.is_keyframe != 0,
				CreatedTime: time.Now(),
			}
			return avEventVideoPacket, Image{}, AudioChunk{}, p
		}
		return avEventError, Image{}, AudioChunk{}, VideoPacket{}

	case avEventAudio:
		if ev.data != nil && ev.data_size > 0 {
			pcm := C.GoBytes(unsafe.Pointer(ev.data), ev.data_size)
			c := AudioChunk{
				Data:        pcm,
				SampleRate:  int(ev.sample_rate),
				Channels:    int(ev.channels),
				PTS:         time.Duration(ev.pts_us) * time.Microsecond,
				Duration:    time.Duration(ev.duration_us) * time.Microsecond,
				CreatedTime: time.Now(),
			}
			return avEventAudio, Image{}, c, VideoPacket{}
		}
		return avEventError, Image{}, AudioChunk{}, VideoPacket{}

	default:
		return code, Image{}, AudioChunk{}, VideoPacket{}
	}
}
