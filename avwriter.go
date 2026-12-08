package videosource

/*
#cgo pkg-config: libavformat libavcodec libavutil libswresample libswscale
#include <stdlib.h>
#include <string.h>
#include "av_writer.h"
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"gocv.io/x/gocv"
)

type avWriter struct {
	mu          sync.Mutex
	ptr         *C.av_writer_t
	closed      bool
	hasAud      bool
	audFmt      AudioFormat
	passthrough bool
	encoderName string
}

func openAVWriter(filename string, codec string, width int, height int, fps int, audioFormat AudioFormat) (*avWriter, error) {
	return openAVWriterEx(filename, codec, width, height, fps, audioFormat, false)
}

func openAVWriterEx(filename string, codec string, width int, height int, fps int, audioFormat AudioFormat, allowHardwareEncode bool) (*avWriter, error) {
	initAVLogLevel()
	cFile := C.CString(filename)
	defer C.free(unsafe.Pointer(cFile))

	cCodec := C.CString(codec)
	defer C.free(unsafe.Pointer(cCodec))

	var errBuf [256]C.char
	sampleRate := 0
	channels := 0
	if audioFormat.IsValid() {
		sampleRate = audioFormat.SampleRate
		channels = audioFormat.Channels
	}
	hwInt := C.int(0)
	if allowHardwareEncode {
		hwInt = C.int(1)
	}

	ptr := C.av_writer_open_ex(
		cFile, cCodec,
		C.int(width), C.int(height), C.int(fps),
		C.int(sampleRate), C.int(channels),
		hwInt,
		&errBuf[0], C.int(len(errBuf)),
	)
	if ptr == nil {
		msg := C.GoString(&errBuf[0])
		if msg == "" {
			msg = "failed to open AV writer"
		}
		return nil, errors.New(msg)
	}

	hasAud := C.av_writer_has_audio(ptr) != 0
	var activeFmt AudioFormat
	if hasAud {
		activeFmt = AudioFormat{SampleRate: sampleRate, Channels: channels}
	}
	encName := C.GoString(C.av_writer_video_encoder_name(ptr))
	return &avWriter{
		ptr:         ptr,
		hasAud:      hasAud,
		audFmt:      activeFmt,
		passthrough: false,
		encoderName: encName,
	}, nil
}

func openAVWriterPassthrough(filename string, videoParams VideoStreamParams, audioFormat AudioFormat) (*avWriter, error) {
	initAVLogLevel()
	if !videoParams.IsValid() {
		return nil, errors.New("invalid video stream parameters for passthrough")
	}
	cFile := C.CString(filename)
	defer C.free(unsafe.Pointer(cFile))

	var cParams C.av_reader_video_params_t
	cParams.codec_id = C.int(videoParams.CodecID)
	cParams.width = C.int(videoParams.Width)
	cParams.height = C.int(videoParams.Height)
	cParams.pix_fmt = C.int(videoParams.PixelFormat)
	cParams.profile = C.int(videoParams.Profile)
	cParams.level = C.int(videoParams.Level)
	cParams.bit_rate = C.int64_t(videoParams.BitRate)
	cParams.time_base_num = C.int(videoParams.TimeBaseNum)
	cParams.time_base_den = C.int(videoParams.TimeBaseDen)
	cParams.fps_num = C.int(videoParams.FPSNum)
	cParams.fps_den = C.int(videoParams.FPSDen)

	var cExtra unsafe.Pointer
	if len(videoParams.ExtraData) > 0 {
		cExtra = C.CBytes(videoParams.ExtraData)
		defer C.free(cExtra)
		cParams.extradata = (*C.uint8_t)(cExtra)
		cParams.extradata_size = C.int(len(videoParams.ExtraData))
	}

	var errBuf [256]C.char
	sampleRate := 0
	channels := 0
	if audioFormat.IsValid() {
		sampleRate = audioFormat.SampleRate
		channels = audioFormat.Channels
	}

	ptr := C.av_writer_open_passthrough(
		cFile,
		&cParams,
		C.int(sampleRate), C.int(channels),
		&errBuf[0], C.int(len(errBuf)),
	)
	if ptr == nil {
		msg := C.GoString(&errBuf[0])
		if msg == "" {
			msg = "failed to open AV passthrough writer"
		}
		return nil, errors.New(msg)
	}

	hasAud := C.av_writer_has_audio(ptr) != 0
	var activeFmt AudioFormat
	if hasAud {
		activeFmt = AudioFormat{SampleRate: sampleRate, Channels: channels}
	}
	return &avWriter{
		ptr:         ptr,
		hasAud:      hasAud,
		audFmt:      activeFmt,
		passthrough: true,
		encoderName: "copy",
	}, nil
}

func (w *avWriter) EncoderName() string {
	if w == nil {
		return ""
	}
	return w.encoderName
}

func (w *avWriter) WriteVideo(mat gocv.Mat, relPTS time.Duration) error {
	if w == nil || mat.Empty() {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.ptr == nil {
		return nil
	}

	// Ensure contiguous CV_8UC3 BGR buffer
	src := mat
	needClose := false
	if mat.Type() != gocv.MatTypeCV8UC3 || !mat.IsContinuous() {
		src = mat.Clone()
		needClose = true
	}
	if needClose {
		defer src.Close()
	}

	data, err := src.DataPtrUint8()
	if err != nil || len(data) == 0 {
		return err
	}
	width := src.Cols()
	height := src.Rows()
	stride := src.Step()
	if stride <= 0 {
		stride = width * 3
	}

	ptsUs := relPTS.Microseconds()
	if ptsUs < 0 {
		ptsUs = 0
	}
	ret := C.av_writer_write_video(
		w.ptr,
		(*C.uint8_t)(unsafe.Pointer(&data[0])),
		C.int(width), C.int(height), C.int(stride),
		C.int64_t(ptsUs),
	)
	if ret < 0 {
		return fmt.Errorf("av_writer_write_video failed: %d", int(ret))
	}
	return nil
}

func (w *avWriter) WriteVideoPacket(pkt VideoPacket, relPTS time.Duration, relDTS time.Duration) error {
	if w == nil || !w.passthrough || len(pkt.Data) == 0 {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.ptr == nil {
		return nil
	}

	ptsUs := relPTS.Microseconds()
	dtsUs := relDTS.Microseconds()
	if dtsUs < 0 {
		dtsUs = 0
	}
	if ptsUs < dtsUs {
		ptsUs = dtsUs
	}
	durUs := pkt.Duration.Microseconds()
	if durUs < 0 {
		durUs = 0
	}
	keyInt := C.int(0)
	if pkt.IsKeyframe {
		keyInt = C.int(1)
	}

	ret := C.av_writer_write_video_packet(
		w.ptr,
		(*C.uint8_t)(unsafe.Pointer(&pkt.Data[0])),
		C.int(len(pkt.Data)),
		C.int64_t(ptsUs),
		C.int64_t(dtsUs),
		C.int64_t(durUs),
		keyInt,
	)
	if ret < 0 {
		return fmt.Errorf("av_writer_write_video_packet failed: %d", int(ret))
	}
	return nil
}

func (w *avWriter) WriteAudio(chunk AudioChunk, relPTS time.Duration) error {
	if w == nil || !w.hasAud || len(chunk.Data) == 0 {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.ptr == nil {
		return nil
	}
	ptsUs := relPTS.Microseconds()
	if ptsUs < 0 {
		ptsUs = 0
	}
	ret := C.av_writer_write_audio(
		w.ptr,
		(*C.uint8_t)(unsafe.Pointer(&chunk.Data[0])),
		C.int(len(chunk.Data)),
		C.int64_t(ptsUs),
	)
	if ret < 0 {
		return fmt.Errorf("av_writer_write_audio failed: %d", int(ret))
	}
	return nil
}

func (w *avWriter) Close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	if w.closed || w.ptr == nil {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	ptr := w.ptr
	w.ptr = nil
	w.mu.Unlock()

	ret := C.av_writer_close(ptr)
	if ret < 0 {
		return fmt.Errorf("av_writer_close failed: %d", int(ret))
	}
	return nil
}

// TranscodePortableFile transcodes srcPath into dstPath scaled to max targetWidth (keeping aspect ratio),
// stream-copying compatible audio tracks, writing to a temporary sibling file and atomically renaming.
func TranscodePortableFile(srcPath string, dstPath string, codec string, targetWidth int, allowHardwareEncode bool) error {
	return TranscodePortableFileWithContext(context.Background(), srcPath, dstPath, codec, targetWidth, allowHardwareEncode)
}

// TranscodePortableFileWithContext is like TranscodePortableFile, but aborts promptly if ctx is cancelled.
func TranscodePortableFileWithContext(ctx context.Context, srcPath string, dstPath string, codec string, targetWidth int, allowHardwareEncode bool) error {
	initAVLogLevel()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if srcPath == "" || dstPath == "" {
		return errors.New("empty transcode source or destination path")
	}
	ext := filepath.Ext(dstPath)
	base := strings.TrimSuffix(dstPath, ext)
	tmpPath := base + ".tmp" + ext

	cSrc := C.CString(srcPath)
	defer C.free(unsafe.Pointer(cSrc))
	cTmp := C.CString(tmpPath)
	defer C.free(unsafe.Pointer(cTmp))
	cCodec := C.CString(codec)
	defer C.free(unsafe.Pointer(cCodec))

	abortFlag := (*C.int)(C.calloc(1, C.sizeof_int))
	if abortFlag == nil {
		return errors.New("failed to allocate transcode abort flag")
	}
	defer C.free(unsafe.Pointer(abortFlag))

	if ctx != nil && ctx.Done() != nil {
		stopWatch := make(chan struct{})
		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			select {
			case <-ctx.Done():
				C.av_transcode_set_abort(abortFlag)
			case <-stopWatch:
			}
		}()
		// Registered after defer C.free(abortFlag) so LIFO guarantees watcher exits before free.
		defer func() {
			close(stopWatch)
			<-watchDone
		}()
	}

	hwInt := C.int(0)
	if allowHardwareEncode {
		hwInt = C.int(1)
	}
	var errBuf [256]C.char
	ret := C.av_transcode_portable_ex(cSrc, cTmp, cCodec, C.int(targetWidth), hwInt, abortFlag, &errBuf[0], C.int(len(errBuf)))
	if ret < 0 {
		_ = os.Remove(tmpPath)
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		msg := C.GoString(&errBuf[0])
		if msg == "" {
			msg = fmt.Sprintf("av_transcode_portable failed: %d", int(ret))
		}
		return errors.New(msg)
	}
	if ctx != nil && ctx.Err() != nil {
		_ = os.Remove(tmpPath)
		return ctx.Err()
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
