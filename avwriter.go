package videosource

/*
#cgo pkg-config: libavformat libavcodec libavutil libswresample libswscale
#include <stdlib.h>
#include "av_writer.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"sync"
	"time"
	"unsafe"

	"gocv.io/x/gocv"
)

type avWriter struct {
	mu     sync.Mutex
	ptr    *C.av_writer_t
	closed bool
	hasAud bool
	audFmt AudioFormat
}

func openAVWriter(filename string, codec string, width int, height int, fps int, audioFormat AudioFormat) (*avWriter, error) {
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

	ptr := C.av_writer_open(
		cFile, cCodec,
		C.int(width), C.int(height), C.int(fps),
		C.int(sampleRate), C.int(channels),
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
	return &avWriter{
		ptr:    ptr,
		hasAud: hasAud,
		audFmt: activeFmt,
	}, nil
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
