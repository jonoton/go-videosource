package videosource

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jonoton/go-framebuffer"
	"github.com/jonoton/go-pubsubmutex"
	"github.com/jonoton/go-ringbuffer"
	"github.com/jonoton/go-sharedmat"
	"github.com/jonoton/go-temporalbuffer"
	log "github.com/sirupsen/logrus"
	"gocv.io/x/gocv"
)

const topicWriterImages = "topic-writer-images"
const defaultPassthroughRetryCooldown = 30 * time.Second

// SaveImage will save an Image
func SaveImage(img Image, t time.Time, saveDirectory string, jpegQuality int, name string, title string, percentage string) (savePath string) {
	savePath = GetImageFilename(t, saveDirectory, name, title, percentage)
	jpgParams := []int{gocv.IMWriteJpegQuality, jpegQuality}
	if img.SharedMat != nil {
		img.SharedMat.Guard.RLock()
		if sharedmat.Filled(&img.SharedMat.Mat) {
			gocv.IMWriteWithParams(savePath, img.SharedMat.Mat, jpgParams)
		}
		img.SharedMat.Guard.RUnlock()
	}
	return
}

// SavePreview will save a smaller Image
func SavePreview(img Image, t time.Time, saveDirectory string, name string, title string, percentage string) (savePath string) {
	savePath = GetImageFilename(t, saveDirectory, name, title, percentage)
	scaledImage := img.ScaleToWidth(128)
	if scaledImage.SharedMat != nil {
		scaledImage.SharedMat.Guard.RLock()
		if sharedmat.Filled(&scaledImage.SharedMat.Mat) {
			gocv.IMWrite(savePath, scaledImage.SharedMat.Mat)
		}
		scaledImage.SharedMat.Guard.RUnlock()
	}
	scaledImage.Cleanup()
	os.Rename(savePath, savePath+".preview")
	return
}

// VideoWriter constants
const (
	ActivityImage  = 0
	ActivityMotion = 1
	ActivityObject = 2
	ActivityFace   = 3
)

type sequencedAudioChunk struct {
	seq   uint64
	chunk AudioChunk
}

type portableTranscodeJob struct {
	fullPath     string
	portablePath string
	codec        string
	targetWidth  int
	allowHW      bool
}

// VideoWriter writes Images (and optional PTS-synchronized AudioChunks)
type VideoWriter struct {
	stateMu             sync.RWMutex
	record              bool
	recording           bool
	startTime           time.Time
	name                string
	saveDirectory       string
	codec               string
	fileType            string
	maxSec              int
	outFps              int
	maxPreSec           int
	bufferSeconds       int
	pubsub              pubsubmutex.PubSub
	preWriteBuffer      ringbuffer.RingBuffer[*Image]
	writeBuffer         temporalbuffer.Buffer[*Image]
	previewImg          *Image
	writerFull          *gocv.VideoWriter
	writerPortable      *gocv.VideoWriter
	avWriterFull        *avWriter
	avWriterPortable    *avWriter
	audioFormat         AudioFormat
	audioPreBuffer      []sequencedAudioChunk
	audioNextSeq        uint64
	audioRetention      time.Duration
	clipBasePTS         time.Duration
	clipHasPTS          bool
	clipBaseTime        time.Time
	clipLastVideoPTS    time.Duration
	clipAudioNextSeq    uint64
	clipAudioStarted    bool
	clipAudioStartPTS   time.Duration
	clipAudioLastEndPTS time.Duration
	clipAudioHasEnd     bool
	clipAudioFormat     AudioFormat
	clipAudioMismatch   bool
	lastClipAudioEndPTS time.Duration
	hasLastClipAudioEnd bool
	closeWg             sync.WaitGroup
	portableJobs             chan portableTranscodeJob
	portableWg               sync.WaitGroup
	portableCtx              context.Context
	portableCancel           context.CancelFunc
	hardwareEncode           bool
	asyncPortable            bool
	passthrough              bool
	passthroughFallback      bool
	passthroughRetryAfter    time.Time
	passthroughRetryCooldown time.Duration
	passthroughWarnNoKF      bool
	videoStreamParams        VideoStreamParams
	packetPreBuffer          []VideoPacket
	inPktSeq                 atomic.Uint64
	hasLastPktSeq            bool
	lastPktSeq               uint64
	waitKeyframeAfterDrop    bool
	clipFullPath        string
	clipPortablePath    string
	clipIsPassthrough   bool
	clipNeedAsyncPort   bool
	rotateOnKeyframe    bool
	latestPreviewMu     sync.Mutex
	latestPreviewImg    *Image
	clipPreviewPending  bool
	clipPreviewTime     time.Time
	activitySec         int
	lastActivityTime    time.Time
	secTick             *time.Ticker
	audioCh             chan AudioChunk
	packetCh            chan VideoPacket
	recordChan          chan bool
	done                chan bool
	cancel              chan bool
	cancelOnce          sync.Once
	videoStats          *VideoStats
	savePreview         bool
	savePortable        bool
	saveFull            bool
	activityType        int
	PortableWidth       int
}

// NewVideoWriter creates a new VideoWriter
func NewVideoWriter(name string, saveDirectory string, codec string, fileType string, bufferSeconds int,
	maxPreSec int, timeoutSec int, maxSec int, outFps int, savePreview bool, savePortable bool, saveFull bool, activityType int) *VideoWriter {
	if saveDirectory == "" || codec == "" || fileType == "" || timeoutSec <= 0 || maxSec <= 0 || outFps <= 0 {
		return nil
	}

	preWriteBufferSize := maxPreSec * outFps
	if preWriteBufferSize < 0 {
		preWriteBufferSize = 0
	}
	writeBufferSize := bufferSeconds * outFps
	if writeBufferSize < 0 {
		writeBufferSize = 0
	}
	writeBufferSize += preWriteBufferSize

	retentionSec := maxPreSec + bufferSeconds + 10
	if retentionSec < 15 {
		retentionSec = 15
	}

	portableCtx, portableCancel := context.WithCancel(context.Background())

	v := &VideoWriter{
		record:         false,
		recording:      false,
		startTime:      time.Time{},
		name:           name,
		saveDirectory:  saveDirectory,
		codec:          codec, // xvid, mp4v, hev1, hvc1, avc1, avc3
		fileType:       fileType,
		maxSec:         maxSec,
		outFps:         outFps,
		maxPreSec:      maxPreSec,
		bufferSeconds:  bufferSeconds,
		pubsub:         *pubsubmutex.NewPubSub(),
		preWriteBuffer: *ringbuffer.New[*Image](preWriteBufferSize),
		writeBuffer: *temporalbuffer.New[*Image](writeBufferSize,
			temporalbuffer.WithReadContinuity(false),
			temporalbuffer.WithDropStrategy(temporalbuffer.DropClosest),
			temporalbuffer.WithFillStrategy(temporalbuffer.NoFill)),
		previewImg:       nil,
		writerFull:       nil,
		writerPortable:   nil,
		audioRetention:   time.Duration(retentionSec) * time.Second,
		activitySec:      timeoutSec,
		lastActivityTime: time.Time{},
		secTick:          time.NewTicker(time.Second),
		audioCh:          make(chan AudioChunk, 512),
		packetCh:         make(chan VideoPacket, 512),
		recordChan:       make(chan bool, 1),
		portableJobs:             make(chan portableTranscodeJob, 64),
		portableCtx:              portableCtx,
		portableCancel:           portableCancel,
		passthroughRetryCooldown: defaultPassthroughRetryCooldown,
		done:             make(chan bool),
		cancel:           make(chan bool),
		videoStats:       NewVideoStats(),
		savePreview:      savePreview,
		savePortable:     savePortable,
		saveFull:         saveFull,
		activityType:     activityType,
		PortableWidth:    1080,
	}
	pubsubmutex.RegisterTopic[*ProcessedImage](&v.pubsub, topicWriterImages)

	return v
}

// SetAudioFormat configures the PCM format for muxing audio into recorded clips.
// Pass an empty AudioFormat{} to disable audio muxing.
func (v *VideoWriter) SetAudioFormat(format AudioFormat) {
	v.stateMu.Lock()
	v.audioFormat = format
	v.stateMu.Unlock()
}

func (v *VideoWriter) getAudioFormat() AudioFormat {
	v.stateMu.RLock()
	defer v.stateMu.RUnlock()
	return v.audioFormat
}

// SetHardwareEncode enables or disables probing hardware video encoders (with software fallback).
func (v *VideoWriter) SetHardwareEncode(enabled bool) {
	v.stateMu.Lock()
	v.hardwareEncode = enabled
	v.stateMu.Unlock()
}

// SetAsyncPortable enables or disables generating Portable copies asynchronously after Full clip close.
func (v *VideoWriter) SetAsyncPortable(enabled bool) {
	v.stateMu.Lock()
	v.asyncPortable = enabled
	v.stateMu.Unlock()
}

// SetPassthrough enables or disables zero-reencode compressed video packet remuxing when stream params are compatible.
func (v *VideoWriter) SetPassthrough(enabled bool) {
	v.stateMu.Lock()
	v.passthrough = enabled
	v.stateMu.Unlock()
}

// SetVideoStreamParams supplies the compressed video stream codec parameters for passthrough remuxing.
func (v *VideoWriter) SetVideoStreamParams(params VideoStreamParams) {
	v.stateMu.Lock()
	v.videoStreamParams = params.Clone()
	v.stateMu.Unlock()
}

// CancelPortableTranscodes aborts any active async portable transcode and skips queued jobs.
func (v *VideoWriter) CancelPortableTranscodes() {
	if v == nil || v.portableCancel == nil {
		return
	}
	v.portableCancel()
}

func (v *VideoWriter) isPassthroughCapable() bool {
	v.stateMu.RLock()
	defer v.stateMu.RUnlock()
	return v.passthrough && v.videoStreamParams.IsValid() && v.videoStreamParams.CanRemuxTo(v.fileType)
}

func (v *VideoWriter) shouldUsePassthrough() bool {
	v.stateMu.RLock()
	defer v.stateMu.RUnlock()
	return v.passthrough && !v.passthroughFallback && v.videoStreamParams.IsValid() && v.videoStreamParams.CanRemuxTo(v.fileType)
}

func (v *VideoWriter) canRecoverPassthrough() bool {
	v.stateMu.RLock()
	defer v.stateMu.RUnlock()
	if !v.passthrough || !v.passthroughFallback {
		return false
	}
	if !v.videoStreamParams.IsValid() || !v.videoStreamParams.CanRemuxTo(v.fileType) {
		return false
	}
	return v.passthroughRetryAfter.IsZero() || !time.Now().Before(v.passthroughRetryAfter)
}

func (v *VideoWriter) setPassthroughFallback(fallback bool, cooldown time.Duration) {
	v.stateMu.Lock()
	v.passthroughFallback = fallback
	if fallback && cooldown > 0 {
		v.passthroughRetryAfter = time.Now().Add(cooldown)
	} else {
		v.passthroughRetryAfter = time.Time{}
	}
	v.stateMu.Unlock()
}

func (v *VideoWriter) clearPacketPreBuffer() {
	for i := range v.packetPreBuffer {
		v.packetPreBuffer[i] = VideoPacket{}
	}
	v.packetPreBuffer = nil
}

func (v *VideoWriter) savePreviewAsync(img *Image, t time.Time) {
	if img == nil {
		return
	}
	saveDir := v.saveDirectory
	name := v.name
	v.closeWg.Add(1)
	go func() {
		defer v.closeWg.Done()
		defer img.Cleanup()
		SavePreview(*img, t, saveDir, name, "", "")
	}()
}

func (v *VideoWriter) getVideoStreamParams() VideoStreamParams {
	v.stateMu.RLock()
	defer v.stateMu.RUnlock()
	return v.videoStreamParams.Clone()
}

func (v *VideoWriter) setLatestPreview(img *Image) {
	var pendingRef *Image
	var pendingTime time.Time
	v.latestPreviewMu.Lock()
	if v.latestPreviewImg != nil {
		v.latestPreviewImg.Cleanup()
	}
	v.latestPreviewImg = img
	if v.clipPreviewPending && img != nil {
		v.clipPreviewPending = false
		pendingTime = v.clipPreviewTime
		pendingRef = img.Ref()
	}
	v.latestPreviewMu.Unlock()
	if pendingRef != nil {
		v.savePreviewAsync(pendingRef, pendingTime)
	}
}

func (v *VideoWriter) getLatestPreviewRef() *Image {
	v.latestPreviewMu.Lock()
	defer v.latestPreviewMu.Unlock()
	if v.latestPreviewImg == nil {
		return nil
	}
	return v.latestPreviewImg.Ref()
}

func (v *VideoWriter) cleanupLatestPreview() {
	v.latestPreviewMu.Lock()
	if v.latestPreviewImg != nil {
		v.latestPreviewImg.Cleanup()
		v.latestPreviewImg = nil
	}
	v.latestPreviewMu.Unlock()
}

func (v *VideoWriter) checkLastActivityTime(img *ProcessedImage) {
	if (v.activityType == ActivityImage && img.Original.IsFilled()) ||
		(v.activityType == ActivityMotion && img.HasMotion()) ||
		(v.activityType == ActivityObject && img.HasObject()) ||
		(v.activityType == ActivityFace && img.HasFace()) {
		v.stateMu.Lock()
		if v.record {
			v.lastActivityTime = time.Now()
		}
		v.stateMu.Unlock()
	}
}

// Start runs the processes
func (v *VideoWriter) Start() {
	imgBufSize := v.bufferSeconds * v.outFps
	if imgBufSize < 0 {
		imgBufSize = 0
	}
	processedImageSub, _ := pubsubmutex.Subscribe[*ProcessedImage](&v.pubsub,
		topicWriterImages, v.pubsub.GetUniqueSubscriberID(), imgBufSize)
	v.portableWg.Add(1)
	go func() {
		defer v.portableWg.Done()
		for job := range v.portableJobs {
			if v.portableCtx.Err() != nil {
				log.Warnf("Skipping queued portable transcode for %s (%s): cancelled", v.name, job.fullPath)
				continue
			}
			if err := TranscodePortableFileWithContext(v.portableCtx, job.fullPath, job.portablePath, job.codec, job.targetWidth, job.allowHW); err != nil {
				if !errors.Is(err, context.Canceled) {
					log.Warnf("Async portable transcode failed (%s -> %s): %v", job.fullPath, job.portablePath, err)
				}
			}
		}
	}()
	go func() {
		v.videoStats.Start()
		wg := sync.WaitGroup{}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		frameBuffer := framebuffer.NewBuffer(ctx, uint(v.outFps),
			framebuffer.WithStaleFrameTolerance[*Image](time.Second))

		// input to framebuffer
		wg.Add(1)
		go func() {
			defer wg.Done()
			addedFrames := 0
		InputLoop:
			for {
				select {
				case msg, ok := <-processedImageSub.Ch:
					processedImage := msg.Data
					if !ok {
						if processedImage != nil {
							processedImage.Cleanup()
						}
						break InputLoop
					}
					if processedImage == nil {
						v.videoStats.AddDropped()
						continue
					}
					if !processedImage.Original.IsFilled() {
						processedImage.Cleanup()
						v.videoStats.AddDropped()
						continue
					}
					v.checkLastActivityTime(processedImage)

					// keep latest decoded image for passthrough thumbnails
					img := processedImage.Original
					if v.shouldUsePassthrough() {
						v.setLatestPreview(img.Ref())
					} else {
						frameBuffer.AddFrame(img.Ref())
						addedFrames++
					}
					processedImage.Cleanup()
				case <-v.cancel:
					break InputLoop
				}
			}
			processedImageSub.Unsubscribe()
			if addedFrames > 0 {
				frameBuffer.Drain()
			}
			frameBuffer.Close()
		}()

		writeBufferChan := v.writeBuffer.GetOldestChan()

		// framebuffer to write buffers
		wg.Add(1)
		go func() {
			defer wg.Done()
			frameBufferChan := frameBuffer.Frames()
			for img := range frameBufferChan {
				if img == nil {
					continue
				}
				v.addImgBuffer(img.Ref())
				img.Cleanup()
			}
			v.writeBuffer.Close()
		}()

		// write to file
		wg.Add(1)
		go func() {
			defer wg.Done()
			audioCh := v.audioCh
			packetCh := v.packetCh
		WriteFileLoop:
			for {
				select {
				case <-v.recordChan:
					v.stateMu.Lock()
					v.record = true
					v.lastActivityTime = time.Now()
					v.stateMu.Unlock()
					if v.shouldUsePassthrough() {
						if v.isStartRecord() {
							v.drainAvailablePackets(packetCh, audioCh)
							v.drainAvailableAudio(audioCh)
							v.flushPassthroughPreBuffer()
						}
					} else if v.isStartRecord() {
						v.transferPreBuffer()
					}
				case chunk, ok := <-audioCh:
					if !ok {
						audioCh = nil
						continue
					}
					v.handleAudioChunk(chunk)
				case pkt, ok := <-packetCh:
					if !ok {
						packetCh = nil
						continue
					}
					v.drainAvailableAudio(audioCh)
					v.handleVideoPacket(pkt)
				case img, ok := <-writeBufferChan:
					if !ok {
						if img != nil {
							img.Cleanup()
						}
						break WriteFileLoop
					}
					if img == nil {
						continue
					}

					if v.shouldUsePassthrough() || v.clipIsPassthrough {
						v.setLatestPreview(img.Ref())
						img.Cleanup()
						continue
					}

					// Drain any immediately queued audio chunks before writing video
					v.drainAvailableAudio(audioCh)

					if v.isStartRecord() {
						v.transferPreBuffer()
						previewImg := img
						if v.previewImg != nil {
							previewImg = v.previewImg
						}
						v.openRecord(*img, *previewImg)
						v.cleanupPreviewImg()
						v.writeRecord(*img)
					} else if v.isRecording() {
						v.writeRecord(*img)
					}
					img.Cleanup()

					if v.isCloseRecord() {
						v.closeRecord()
						v.cleanupPreviewImg()
						v.clearWriteBuffer()
					}
				case <-v.secTick.C:
					if v.isRecordExpired() {
						if v.clipIsPassthrough || v.canRecoverPassthrough() {
							// Rotate cleanly on the next keyframe; force rotate if overdue by >5s.
							v.stateMu.RLock()
							overdue := !v.startTime.IsZero() && time.Since(v.startTime) > (time.Duration(v.maxSec+5)*time.Second)
							v.stateMu.RUnlock()
							if overdue {
								wasPassthrough := v.clipIsPassthrough
								v.rotateOnKeyframe = false
								v.closeRecord()
								v.cleanupPreviewImg()
								if !wasPassthrough {
									v.clearWriteBuffer()
								}
							} else {
								v.rotateOnKeyframe = true
							}
						} else {
							v.closeRecord()
							v.cleanupPreviewImg()
							v.clearWriteBuffer()
						}
					}
					if v.isActivityExpired() {
						v.stateMu.Lock()
						v.record = false
						v.lastActivityTime = time.Time{}
						v.stateMu.Unlock()
						v.rotateOnKeyframe = false
						v.closeRecord()
						v.cleanupPreviewImg()
						v.clearWriteBuffer()
					}
				}
			}
			select {
			case <-v.recordChan:
				v.stateMu.Lock()
				v.record = true
				v.lastActivityTime = time.Now()
				v.stateMu.Unlock()
			default:
			}
			v.drainAvailablePackets(packetCh, audioCh)
			v.drainAvailableAudio(audioCh)
			if v.shouldUsePassthrough() && v.isStartRecord() {
				v.flushPassthroughPreBuffer()
			} else if !v.shouldUsePassthrough() && v.isStartRecord() && v.hasPreBuffer() {
				preImgs := v.preWriteBuffer.GetAll()
				if len(preImgs) > 0 {
					previewImg := preImgs[len(preImgs)-1]
					v.openRecord(*preImgs[0], *previewImg)
					if v.isRecording() {
						for _, pImg := range preImgs {
							if pImg != nil {
								v.writeRecord(*pImg)
							}
						}
					}
					for _, pImg := range preImgs {
						if pImg != nil {
							pImg.Cleanup()
						}
					}
				}
			}
			v.closeRecord()
			v.cleanupPreviewImg()
			v.cleanupLatestPreview()
		}()

		// cleanup
		wg.Wait()
		v.preWriteBuffer.Stop()
		v.closeWg.Wait()
		close(v.portableJobs)
		v.portableWg.Wait()
		v.portableCancel()
		v.secTick.Stop()
		v.videoStats.Close()
		v.pubsub.Close()
		close(v.done)
	}()
}

func (v *VideoWriter) drainAvailableAudio(audioCh <-chan AudioChunk) {
	if audioCh == nil {
		return
	}
	for {
		select {
		case chunk, ok := <-audioCh:
			if !ok {
				return
			}
			v.handleAudioChunk(chunk)
		default:
			return
		}
	}
}

func (v *VideoWriter) handleAudioChunk(chunk AudioChunk) {
	if len(chunk.Data) == 0 || !chunk.Format().IsValid() {
		return
	}
	// Update target audio format for the next clip if not set yet or changed upstream.
	if curFmt := v.getAudioFormat(); !curFmt.IsValid() || curFmt != chunk.Format() {
		v.SetAudioFormat(chunk.Format())
	}
	// If source reconnected and re-anchored PTS backward significantly, reset the pre-buffer.
	if n := len(v.audioPreBuffer); n > 0 && chunk.PTS+2*time.Second < v.audioPreBuffer[n-1].chunk.PTS {
		v.audioPreBuffer = v.audioPreBuffer[:0]
		v.clipAudioNextSeq = 0
		v.hasLastClipAudioEnd = false
		v.clipAudioStarted = false
	}
	v.audioNextSeq++
	v.audioPreBuffer = append(v.audioPreBuffer, sequencedAudioChunk{
		seq:   v.audioNextSeq,
		chunk: chunk,
	})
	// Prune chunks outside the rolling retention window (by PTS, wall-clock age, and hard cap).
	latestEnd := chunk.EndPTS()
	cutoff := latestEnd - v.audioRetention
	now := time.Now()
	maxAge := v.audioRetention + 5*time.Second
	maxChunks := int(v.audioRetention.Seconds()) * 100
	if maxChunks < 2048 {
		maxChunks = 2048
	}
	pruneIdx := 0
	for pruneIdx < len(v.audioPreBuffer) {
		c := v.audioPreBuffer[pruneIdx].chunk
		tooOldPTS := c.EndPTS() < cutoff
		tooOldWall := !c.CreatedTime.IsZero() && now.Sub(c.CreatedTime) > maxAge
		overCap := len(v.audioPreBuffer)-pruneIdx > maxChunks
		if tooOldPTS || tooOldWall || overCap {
			pruneIdx++
			continue
		}
		break
	}
	if pruneIdx > 0 {
		remaining := len(v.audioPreBuffer) - pruneIdx
		copy(v.audioPreBuffer, v.audioPreBuffer[pruneIdx:])
		v.audioPreBuffer = v.audioPreBuffer[:remaining]
	}

	if v.isRecording() && (v.avWriterFull != nil || v.avWriterPortable != nil) {
		frameInterval := time.Second / time.Duration(v.outFps)
		v.flushAudioUpTo(v.clipLastVideoPTS+frameInterval, false)
	}
}

func (v *VideoWriter) flushAudioUpTo(maxPTS time.Duration, trimEnd bool) {
	if v.avWriterFull == nil && v.avWriterPortable == nil {
		return
	}
	for _, sc := range v.audioPreBuffer {
		if sc.seq < v.clipAudioNextSeq {
			continue
		}
		chunk := sc.chunk
		if trimEnd {
			if chunk.PTS >= maxPTS {
				break
			}
		} else if chunk.PTS > maxPTS {
			break
		}
		// Guard against feeding mismatched PCM format into an open AV writer mid-clip (M2).
		if v.clipAudioFormat.IsValid() && chunk.Format() != v.clipAudioFormat {
			if !v.clipAudioMismatch {
				v.clipAudioMismatch = true
				log.Warnf("Skipping audio chunk with format %+v for %s (open clip expects %+v); will apply on next clip",
					chunk.Format(), v.name, v.clipAudioFormat)
			}
			v.clipAudioNextSeq = sc.seq + 1
			continue
		}
		var outChunk AudioChunk
		if !v.clipAudioStarted {
			startPTS := v.clipAudioStartPTS
			if chunk.EndPTS() <= startPTS {
				continue
			}
			trimmed, ok := chunk.TrimBefore(startPTS)
			if !ok {
				continue
			}
			outChunk = trimmed
			v.clipAudioStarted = true
		} else {
			// Pass subsequent chunks intact without PTS-based trimming so minor
			// RTP/resampler jitter never chops real audio samples.
			outChunk = chunk
		}
		partiallyTrimmed := false
		if trimEnd && outChunk.EndPTS() > maxPTS {
			trimmed, ok := outChunk.TrimAfter(maxPTS)
			if !ok {
				break
			}
			outChunk = trimmed
			partiallyTrimmed = true
		}
		relPTS := outChunk.PTS - v.clipBasePTS
		if relPTS < 0 {
			relPTS = 0
		}
		if v.avWriterFull != nil {
			if err := v.avWriterFull.WriteAudio(outChunk, relPTS); err != nil {
				log.Warnf("avWriterFull WriteAudio error (%s): %v", v.name, err)
			}
		}
		if v.avWriterPortable != nil {
			if err := v.avWriterPortable.WriteAudio(outChunk, relPTS); err != nil {
				log.Warnf("avWriterPortable WriteAudio error (%s): %v", v.name, err)
			}
		}
		v.clipAudioLastEndPTS = outChunk.EndPTS()
		v.clipAudioHasEnd = true
		if partiallyTrimmed {
			// Leave sc.seq unadvanced so the next clip can consume the remaining tail via TrimBefore.
			break
		}
		v.clipAudioNextSeq = sc.seq + 1
	}
}

// Trigger starts or extends recording without blocking the caller.
func (v *VideoWriter) Trigger() {
	if v.IsDone() {
		return
	}
	v.stateMu.Lock()
	if v.record {
		v.lastActivityTime = time.Now()
	}
	v.stateMu.Unlock()
	select {
	case <-v.cancel:
	case v.recordChan <- true:
	default:
	}
}

// Send Image to write
func (v *VideoWriter) Send(img ProcessedImage) {
	if v.IsDone() {
		img.Cleanup()
		return
	}
	pubsubmutex.Publish(&v.pubsub,
		pubsubmutex.Message[*ProcessedImage]{Topic: topicWriterImages, Data: &img})
}

// SendAudio sends a normalized PCM AudioChunk to be muxed with recorded video.
func (v *VideoWriter) SendAudio(chunk AudioChunk) {
	if v.IsDone() || len(chunk.Data) == 0 {
		return
	}
	select {
	case v.audioCh <- chunk:
	default:
	}
}

// SendVideoPacket sends a compressed VideoPacket for passthrough stream-copy recording.
func (v *VideoWriter) SendVideoPacket(pkt VideoPacket) {
	if v.IsDone() || len(pkt.Data) == 0 {
		return
	}
	if pkt.Seq == 0 {
		pkt.Seq = v.inPktSeq.Add(1)
	}
	select {
	case v.packetCh <- pkt:
		return
	default:
	}
	timer := time.NewTimer(15 * time.Millisecond)
	defer timer.Stop()
	select {
	case v.packetCh <- pkt:
	case <-v.cancel:
	case <-v.done:
	case <-timer.C:
	}
}

// Close notified by caller that input stream is done/closed
func (v *VideoWriter) Close() {
	v.cancelOnce.Do(func() {
		close(v.cancel)
	})
}

// Wait until done
func (v *VideoWriter) Wait() {
	<-v.done
}

func (v *VideoWriter) isStartRecord() bool {
	v.stateMu.RLock()
	defer v.stateMu.RUnlock()
	return v.record && !v.recording
}

func (v *VideoWriter) isCloseRecord() bool {
	v.stateMu.RLock()
	defer v.stateMu.RUnlock()
	return !v.record && v.recording
}

func (v *VideoWriter) isRecording() bool {
	v.stateMu.RLock()
	defer v.stateMu.RUnlock()
	return v.recording
}

func (v *VideoWriter) hasPreBuffer() bool {
	return v.maxPreSec > 0
}

func (v *VideoWriter) addImgBuffer(img *Image) {
	if img == nil {
		return
	}
	v.stateMu.RLock()
	recording := v.recording
	startRecord := v.record && !v.recording
	v.stateMu.RUnlock()

	if !recording && v.hasPreBuffer() {
		v.preWriteBuffer.Add(img)
	} else if startRecord || recording {
		v.writeBuffer.Add(img)
	} else {
		img.Cleanup()
	}
}

func (v *VideoWriter) transferPreBuffer() {
	if !v.hasPreBuffer() {
		return
	}
	imgs := v.preWriteBuffer.GetAll()
	if len(imgs) > 0 {
		v.cleanupPreviewImg()
		v.previewImg = imgs[len(imgs)-1].Ref()
	}
	v.writeBuffer.AddAll(imgs)
}

func (v *VideoWriter) cleanupPreviewImg() {
	if v.previewImg != nil {
		v.previewImg.Cleanup()
		v.previewImg = nil
	}
}

func (v *VideoWriter) clearWriteBuffer() {
	curImgs := v.writeBuffer.GetAll()
	for _, img := range curImgs {
		if img != nil {
			img.Cleanup()
		}
	}
}

func (v *VideoWriter) drainAvailablePackets(packetCh <-chan VideoPacket, audioCh <-chan AudioChunk) {
	if packetCh == nil {
		return
	}
	for {
		select {
		case pkt, ok := <-packetCh:
			if !ok {
				return
			}
			v.drainAvailableAudio(audioCh)
			v.handleVideoPacket(pkt)
		default:
			return
		}
	}
}

func (v *VideoWriter) prunePacketPreBuffer(latestPTS time.Duration) {
	if len(v.packetPreBuffer) == 0 {
		return
	}
	keepDur := time.Duration(v.maxPreSec+4) * time.Second
	if keepDur < 4*time.Second {
		keepDur = 4 * time.Second
	}
	maxPkts := (v.maxPreSec + 6) * 120
	if maxPkts < 1024 {
		maxPkts = 1024
	}
	cutoff := latestPTS - keepDur

	// Advance pruneIdx only to keyframe boundaries so index 0 stays a keyframe whenever possible.
	pruneIdx := 0
	for i := 1; i < len(v.packetPreBuffer); i++ {
		if !v.packetPreBuffer[i].IsKeyframe {
			continue
		}
		if v.packetPreBuffer[i].PTS <= cutoff || len(v.packetPreBuffer)-i > maxPkts {
			pruneIdx = i
		} else {
			break
		}
	}
	// Hard safety cap if a single GOP exceeds maxPkts*2 without a new keyframe:
	// never slice past index 0 into orphan P-frames; clear and fall back to encoding until the next keyframe.
	if len(v.packetPreBuffer)-pruneIdx > maxPkts*2 {
		log.Warnf("Passthrough pre-buffer for %s exceeded %d packets without a new keyframe; falling back to encoding until next keyframe", v.name, maxPkts*2)
		v.clearPacketPreBuffer()
		v.setPassthroughFallback(true, 0)
		return
	}
	if pruneIdx > 0 {
		rem := len(v.packetPreBuffer) - pruneIdx
		copy(v.packetPreBuffer, v.packetPreBuffer[pruneIdx:])
		v.packetPreBuffer = v.packetPreBuffer[:rem]
	}
}

func (v *VideoWriter) handleVideoPacket(pkt VideoPacket) {
	if len(pkt.Data) == 0 || !v.isPassthroughCapable() {
		return
	}
	seqGap := false
	if pkt.Seq > 0 {
		if v.hasLastPktSeq && pkt.Seq != v.lastPktSeq+1 {
			seqGap = true
		}
		v.lastPktSeq = pkt.Seq
		v.hasLastPktSeq = true
	}
	if !v.shouldUsePassthrough() {
		// Recover passthrough once cooldown elapses and a fresh keyframe arrives while idle,
		// between segments, or when rotating an expired encoded fallback segment.
		if pkt.IsKeyframe && v.canRecoverPassthrough() {
			if !v.isRecording() {
				v.setPassthroughFallback(false, 0)
				v.passthroughWarnNoKF = false
				v.waitKeyframeAfterDrop = false
				v.clearWriteBuffer()
				for _, img := range v.preWriteBuffer.GetAll() {
					if img != nil {
						img.Cleanup()
					}
				}
				v.packetPreBuffer = append(v.packetPreBuffer[:0], pkt)
				if v.isStartRecord() {
					v.flushPassthroughPreBuffer()
				}
			} else if !v.clipIsPassthrough && (v.rotateOnKeyframe || v.isRecordExpired()) {
				v.rotateOnKeyframe = false
				v.closeRecord()
				v.cleanupPreviewImg()
				v.clearWriteBuffer()
				for _, img := range v.preWriteBuffer.GetAll() {
					if img != nil {
						img.Cleanup()
					}
				}
				v.setPassthroughFallback(false, 0)
				v.passthroughWarnNoKF = false
				v.waitKeyframeAfterDrop = false
				if v.isStartRecord() {
					v.openPassthroughRecord(pkt)
					if v.isRecording() {
						v.writePassthroughPacket(pkt)
					}
				} else {
					v.packetPreBuffer = append(v.packetPreBuffer[:0], pkt)
				}
			}
		}
		return
	}
	if v.activityType == ActivityImage {
		v.stateMu.Lock()
		if v.record {
			v.lastActivityTime = time.Now()
		}
		v.stateMu.Unlock()
	}

	if seqGap {
		log.Warnf("Passthrough packet gap detected for %s; resyncing at next keyframe", v.name)
		if v.isRecording() && v.clipIsPassthrough {
			v.rotateOnKeyframe = false
			v.closeRecord()
			v.cleanupPreviewImg()
			v.clearPacketPreBuffer()
			if !pkt.IsKeyframe {
				v.waitKeyframeAfterDrop = true
				v.videoStats.AddDropped()
				return
			}
			v.waitKeyframeAfterDrop = false
			if v.isStartRecord() {
				v.openPassthroughRecord(pkt)
				if v.isRecording() {
					v.writePassthroughPacket(pkt)
				}
			}
			return
		}
		v.clearPacketPreBuffer()
		if !pkt.IsKeyframe {
			v.waitKeyframeAfterDrop = true
			v.videoStats.AddDropped()
			return
		}
		v.waitKeyframeAfterDrop = false
	}

	if v.waitKeyframeAfterDrop {
		if !pkt.IsKeyframe {
			v.videoStats.AddDropped()
			return
		}
		v.waitKeyframeAfterDrop = false
	}

	if v.isRecording() && v.clipIsPassthrough {
		ptsExpired := v.clipHasPTS && v.maxSec > 0 && (pkt.PTS-v.clipBasePTS) >= time.Duration(v.maxSec)*time.Second
		if pkt.IsKeyframe && (v.rotateOnKeyframe || ptsExpired || v.isRecordExpired()) {
			v.rotateOnKeyframe = false
			v.closeRecord()
			v.cleanupPreviewImg()
			if v.isStartRecord() {
				v.openPassthroughRecord(pkt)
				if v.isRecording() {
					v.writePassthroughPacket(pkt)
				}
			}
			return
		}
		v.writePassthroughPacket(pkt)
		return
	}

	// Not currently recording: maintain GOP-aligned pre-buffer
	if n := len(v.packetPreBuffer); n > 0 && pkt.PTS+2*time.Second < v.packetPreBuffer[n-1].PTS {
		v.clearPacketPreBuffer()
		if !pkt.IsKeyframe {
			v.setPassthroughFallback(true, 0)
			return
		}
	}
	if pkt.IsKeyframe {
		v.passthroughWarnNoKF = false
	}
	v.packetPreBuffer = append(v.packetPreBuffer, pkt)
	v.prunePacketPreBuffer(pkt.PTS)

	if v.isStartRecord() {
		v.flushPassthroughPreBuffer()
	}
}

func (v *VideoWriter) flushPassthroughPreBuffer() {
	if !v.shouldUsePassthrough() || !v.isStartRecord() {
		return
	}
	if len(v.packetPreBuffer) == 0 {
		if v.activityType != ActivityImage && !v.passthroughWarnNoKF {
			v.passthroughWarnNoKF = true
			log.Warnf("Passthrough pre-buffer for %s is empty on trigger; waiting for next keyframe", v.name)
		}
		return
	}
	latestPTS := v.packetPreBuffer[len(v.packetPreBuffer)-1].PTS
	startIdx := -1
	if v.maxPreSec > 0 {
		targetPTS := latestPTS - time.Duration(v.maxPreSec)*time.Second
		for i, p := range v.packetPreBuffer {
			if p.IsKeyframe {
				if p.PTS <= targetPTS || startIdx == -1 {
					startIdx = i
				}
				if p.PTS >= targetPTS {
					break
				}
			}
		}
	} else {
		// Start from the latest buffered keyframe so long-GOP streams still capture the triggered event.
		for i := len(v.packetPreBuffer) - 1; i >= 0; i-- {
			if v.packetPreBuffer[i].IsKeyframe {
				startIdx = i
				break
			}
		}
	}
	if startIdx < 0 {
		if !v.passthroughWarnNoKF {
			v.passthroughWarnNoKF = true
			log.Warnf("Passthrough pre-buffer for %s has %d packets and 0 keyframes; waiting for next keyframe", v.name, len(v.packetPreBuffer))
		}
		return
	}
	v.passthroughWarnNoKF = false
	toWrite := v.packetPreBuffer[startIdx:]
	v.openPassthroughRecord(toWrite[0])
	if v.isRecording() {
		for _, p := range toWrite {
			v.writePassthroughPacket(p)
		}
		v.packetPreBuffer = v.packetPreBuffer[:0]
	}
}

func (v *VideoWriter) openPassthroughRecord(firstPkt VideoPacket) {
	timeNow := time.Now()
	audFmt := v.getAudioFormat()
	params := v.getVideoStreamParams()
	if !params.IsValid() {
		return
	}

	v.clipHasPTS = true
	basePTS := firstPkt.PTS
	if firstPkt.DTS < basePTS {
		basePTS = firstPkt.DTS
	}
	v.clipBasePTS = basePTS
	v.clipBaseTime = firstPkt.CreatedTime
	v.clipLastVideoPTS = firstPkt.PTS
	v.clipAudioNextSeq = 0
	v.clipAudioStarted = false
	v.clipAudioHasEnd = false
	v.clipAudioStartPTS = v.clipBasePTS
	if v.hasLastClipAudioEnd {
		diff := v.clipBasePTS - v.lastClipAudioEndPTS
		if diff < 0 {
			diff = -diff
		}
		if diff <= 500*time.Millisecond {
			v.clipAudioStartPTS = v.lastClipAudioEndPTS
		}
	}
	v.clipAudioFormat = audFmt
	v.clipAudioMismatch = false
	v.clipIsPassthrough = true
	v.clipFullPath = ""
	v.clipPortablePath = ""
	v.clipNeedAsyncPort = false
	v.rotateOnKeyframe = false

	// When portableOnly is true (saveFull == false && savePortable == true),
	// write the stream-copied clip directly to the _Portable filename so HTTP/apps list it with zero transcoding.
	if v.saveFull {
		fullPath := GetVideoFilename(timeNow, v.saveDirectory, v.name, v.fileType, false)
		wFull, err := openAVWriterPassthrough(fullPath, params, audFmt)
		if err != nil {
			log.Warnf("Could not open AV passthrough writer full (%s): %v; falling back to encoding", fullPath, err)
			v.clipIsPassthrough = false
			v.clearPacketPreBuffer()
			v.setPassthroughFallback(true, v.passthroughRetryCooldown)
			return
		}
		v.avWriterFull = wFull
		v.clipFullPath = fullPath
		if v.savePortable {
			v.clipPortablePath = GetVideoFilename(timeNow, v.saveDirectory, v.name, v.fileType, true)
			v.clipNeedAsyncPort = true
		}
		v.stateMu.Lock()
		v.recording = true
		v.startTime = timeNow
		v.stateMu.Unlock()
	} else if v.savePortable {
		portablePath := GetVideoFilename(timeNow, v.saveDirectory, v.name, v.fileType, true)
		wPort, err := openAVWriterPassthrough(portablePath, params, audFmt)
		if err != nil {
			log.Warnf("Could not open AV passthrough writer portable (%s): %v; falling back to encoding", portablePath, err)
			v.clipIsPassthrough = false
			v.clearPacketPreBuffer()
			v.setPassthroughFallback(true, v.passthroughRetryCooldown)
			return
		}
		v.avWriterPortable = wPort
		v.clipPortablePath = portablePath
		v.stateMu.Lock()
		v.recording = true
		v.startTime = timeNow
		v.stateMu.Unlock()
	}

	if v.isRecording() && v.savePreview {
		var prev *Image
		v.latestPreviewMu.Lock()
		if v.latestPreviewImg != nil {
			prev = v.latestPreviewImg.Ref()
			v.clipPreviewPending = false
		} else {
			v.clipPreviewPending = true
			v.clipPreviewTime = timeNow
		}
		v.latestPreviewMu.Unlock()
		if prev != nil {
			v.savePreviewAsync(prev, timeNow)
		}
	}
}

func (v *VideoWriter) writePassthroughPacket(pkt VideoPacket) {
	v.videoStats.AddAccepted()

	relPTS := pkt.PTS - v.clipBasePTS
	if relPTS < 0 {
		relPTS = 0
	}
	relDTS := pkt.DTS - v.clipBasePTS
	if relDTS < 0 {
		relDTS = 0
	}
	if relPTS < relDTS {
		relPTS = relDTS
	}
	if pkt.PTS > v.clipLastVideoPTS {
		v.clipLastVideoPTS = pkt.PTS
	}

	if v.avWriterFull != nil {
		if err := v.avWriterFull.WriteVideoPacket(pkt, relPTS, relDTS); err != nil {
			log.Warnf("avWriterFull WriteVideoPacket error (%s): %v", v.name, err)
		}
	}
	if v.avWriterPortable != nil {
		if err := v.avWriterPortable.WriteVideoPacket(pkt, relPTS, relDTS); err != nil {
			log.Warnf("avWriterPortable WriteVideoPacket error (%s): %v", v.name, err)
		}
	}

	if v.avWriterFull != nil || v.avWriterPortable != nil {
		pktInterval := pkt.Duration
		if pktInterval <= 0 {
			fps := v.outFps
			if pFPS := v.getVideoStreamParams().FPS(); pFPS > 0 {
				fps = pFPS
			}
			if fps <= 0 {
				fps = 30
			}
			pktInterval = time.Second / time.Duration(fps)
		}
		v.flushAudioUpTo(v.clipLastVideoPTS+pktInterval, false)
	}
}

func (v *VideoWriter) openRecord(img Image, preview Image) {
	timeNow := time.Now()
	audFmt := v.getAudioFormat()
	v.stateMu.RLock()
	hwEnc := v.hardwareEncode
	asyncPort := v.asyncPortable
	v.stateMu.RUnlock()
	useAsyncPortable := v.saveFull && v.savePortable && asyncPort
	useAV := audFmt.IsValid() || hwEnc || useAsyncPortable
	v.clipIsPassthrough = false
	v.clipFullPath = ""
	v.clipPortablePath = ""
	v.clipNeedAsyncPort = false
	v.rotateOnKeyframe = false

	v.clipHasPTS = img.HasPTS()
	v.clipBasePTS = img.PTS()
	v.clipBaseTime = img.CreatedTime()
	v.clipLastVideoPTS = v.clipBasePTS
	v.clipAudioNextSeq = 0
	v.clipAudioStarted = false
	v.clipAudioHasEnd = false
	v.clipAudioStartPTS = v.clipBasePTS
	if v.hasLastClipAudioEnd {
		diff := v.clipBasePTS - v.lastClipAudioEndPTS
		if diff < 0 {
			diff = -diff
		}
		if diff <= 500*time.Millisecond {
			v.clipAudioStartPTS = v.lastClipAudioEndPTS
		}
	}
	v.clipAudioFormat = audFmt
	v.clipAudioMismatch = false

	if v.saveFull {
		saveFilenameFull := GetVideoFilename(timeNow, v.saveDirectory, v.name, v.fileType, false)
		openedAV := false
		if useAV {
			wFull, err := openAVWriterEx(saveFilenameFull, v.codec, img.Width(), img.Height(), v.outFps, audFmt, hwEnc)
			if err == nil {
				v.stateMu.Lock()
				v.recording = true
				v.stateMu.Unlock()
				v.avWriterFull = wFull
				v.clipFullPath = saveFilenameFull
				if useAsyncPortable {
					v.clipPortablePath = GetVideoFilename(timeNow, v.saveDirectory, v.name, v.fileType, true)
					v.clipNeedAsyncPort = true
				}
				openedAV = true
			} else {
				log.Warnf("Could not open AV writer full (%s): %v; falling back to video-only gocv writer", saveFilenameFull, err)
			}
		}
		if !openedAV {
			wFull, err := gocv.VideoWriterFile(saveFilenameFull,
				v.codec, float64(v.outFps),
				img.Width(), img.Height(), true)
			if err == nil {
				v.stateMu.Lock()
				v.recording = true
				v.stateMu.Unlock()
				v.writerFull = wFull
			} else {
				log.Error("Could not open gocv writer full")
			}
		}
	}
	if v.savePortable && !v.clipNeedAsyncPort {
		scaledImage := img.ScaleToWidth(v.PortableWidth)
		saveFilenamePortable := GetVideoFilename(timeNow, v.saveDirectory, v.name, v.fileType, true)
		openedAV := false
		if useAV {
			wPortable, err := openAVWriterEx(saveFilenamePortable, v.codec, scaledImage.Width(), scaledImage.Height(), v.outFps, audFmt, hwEnc)
			if err == nil {
				v.stateMu.Lock()
				v.recording = true
				v.stateMu.Unlock()
				v.avWriterPortable = wPortable
				openedAV = true
			} else {
				log.Warnf("Could not open AV writer portable (%s): %v; falling back to video-only gocv writer", saveFilenamePortable, err)
			}
		}
		if !openedAV {
			wPortable, err := gocv.VideoWriterFile(saveFilenamePortable,
				v.codec, float64(v.outFps),
				scaledImage.Width(), scaledImage.Height(), true)
			if err == nil {
				v.stateMu.Lock()
				v.recording = true
				v.stateMu.Unlock()
				v.writerPortable = wPortable
			} else {
				log.Error("Could not open gocv writer portable")
			}
		}
		scaledImage.Cleanup()
	}
	if v.isRecording() {
		v.stateMu.Lock()
		v.startTime = timeNow
		v.stateMu.Unlock()
		if v.savePreview {
			v.savePreviewAsync(preview.Ref(), timeNow)
		}
	}
}

func (v *VideoWriter) closeRecord() {
	if v.avWriterFull != nil || v.avWriterPortable != nil {
		fps := v.outFps
		if v.clipIsPassthrough {
			if pFPS := v.getVideoStreamParams().FPS(); pFPS > 0 {
				fps = pFPS
			}
		}
		if fps <= 0 {
			fps = 30
		}
		frameInterval := time.Second / time.Duration(fps)
		v.flushAudioUpTo(v.clipLastVideoPTS+frameInterval, true)
		if v.clipAudioHasEnd {
			v.lastClipAudioEndPTS = v.clipAudioLastEndPTS
			v.hasLastClipAudioEnd = true
		}
	}
	if v.avWriterFull != nil || v.avWriterPortable != nil {
		wFull := v.avWriterFull
		wPortable := v.avWriterPortable
		v.avWriterFull = nil
		v.avWriterPortable = nil
		fullPath := v.clipFullPath
		portablePath := v.clipPortablePath
		needAsyncPort := v.clipNeedAsyncPort
		v.clipFullPath = ""
		v.clipPortablePath = ""
		v.clipNeedAsyncPort = false
		v.clipIsPassthrough = false
		v.latestPreviewMu.Lock()
		v.clipPreviewPending = false
		v.latestPreviewMu.Unlock()
		v.stateMu.RLock()
		hwEnc := v.hardwareEncode
		v.stateMu.RUnlock()
		codec := v.codec
		portableWidth := v.PortableWidth
		name := v.name
		v.closeWg.Add(1)
		go func() {
			defer v.closeWg.Done()
			fullClosedOK := true
			if wFull != nil {
				if err := wFull.Close(); err != nil {
					fullClosedOK = false
					log.Warnf("avWriterFull Close error (%s): %v", name, err)
				}
			}
			if wPortable != nil {
				if err := wPortable.Close(); err != nil {
					log.Warnf("avWriterPortable Close error (%s): %v", name, err)
				}
			}
			if needAsyncPort && fullClosedOK && fullPath != "" && portablePath != "" {
				job := portableTranscodeJob{
					fullPath:     fullPath,
					portablePath: portablePath,
					codec:        codec,
					targetWidth:  portableWidth,
					allowHW:      hwEnc,
				}
				select {
				case v.portableJobs <- job:
				default:
					log.Warnf("Portable transcode queue full for %s; skipping portable transcode for %s", name, job.fullPath)
				}
			}
		}()
	}
	if v.writerFull != nil {
		v.writerFull.Close()
		v.writerFull = nil
	}
	if v.writerPortable != nil {
		v.writerPortable.Close()
		v.writerPortable = nil
	}
	v.stateMu.Lock()
	v.startTime = time.Time{}
	v.recording = false
	v.stateMu.Unlock()
}

func (v *VideoWriter) isRecordExpired() bool {
	v.stateMu.RLock()
	defer v.stateMu.RUnlock()
	return !v.startTime.IsZero() && time.Since(v.startTime) > (time.Duration(v.maxSec)*time.Second)
}

func (v *VideoWriter) isActivityExpired() bool {
	v.stateMu.RLock()
	defer v.stateMu.RUnlock()
	return !v.lastActivityTime.IsZero() && time.Since(v.lastActivityTime) > (time.Duration(v.activitySec)*time.Second)
}

func (v *VideoWriter) writeRecord(img Image) {
	v.videoStats.AddAccepted()

	var relPTS time.Duration
	if v.clipHasPTS && img.HasPTS() {
		relPTS = img.PTS() - v.clipBasePTS
		if relPTS < 0 {
			relPTS = 0
		}
		v.clipLastVideoPTS = img.PTS()
	} else {
		relPTS = img.CreatedTime().Sub(v.clipBaseTime)
		if relPTS < 0 {
			relPTS = 0
		}
		v.clipLastVideoPTS = v.clipBasePTS + relPTS
	}

	if v.avWriterFull != nil {
		if img.SharedMat != nil {
			img.SharedMat.Guard.RLock()
			if sharedmat.Filled(&img.SharedMat.Mat) {
				if err := v.avWriterFull.WriteVideo(img.SharedMat.Mat, relPTS); err != nil {
					log.Warnf("avWriterFull WriteVideo error (%s): %v", v.name, err)
				}
			}
			img.SharedMat.Guard.RUnlock()
		}
	} else if v.writerFull != nil {
		if img.SharedMat != nil {
			img.SharedMat.Guard.RLock()
			if sharedmat.Filled(&img.SharedMat.Mat) {
				v.writerFull.Write(img.SharedMat.Mat)
			}
			img.SharedMat.Guard.RUnlock()
		}
	}

	if v.avWriterPortable != nil {
		scaledImage := img.ScaleToWidth(v.PortableWidth)
		if scaledImage.SharedMat != nil {
			scaledImage.SharedMat.Guard.RLock()
			if sharedmat.Filled(&scaledImage.SharedMat.Mat) {
				if err := v.avWriterPortable.WriteVideo(scaledImage.SharedMat.Mat, relPTS); err != nil {
					log.Warnf("avWriterPortable WriteVideo error (%s): %v", v.name, err)
				}
			}
			scaledImage.SharedMat.Guard.RUnlock()
		}
		scaledImage.Cleanup()
	} else if v.writerPortable != nil {
		scaledImage := img.ScaleToWidth(v.PortableWidth)
		if scaledImage.SharedMat != nil {
			scaledImage.SharedMat.Guard.RLock()
			if sharedmat.Filled(&scaledImage.SharedMat.Mat) {
				v.writerPortable.Write(scaledImage.SharedMat.Mat)
			}
			scaledImage.SharedMat.Guard.RUnlock()
		}
		scaledImage.Cleanup()
	}

	if v.avWriterFull != nil || v.avWriterPortable != nil {
		frameInterval := time.Second / time.Duration(v.outFps)
		v.flushAudioUpTo(v.clipLastVideoPTS+frameInterval, false)
	}
}

// GetBaseFilename will return a formatted base filename with current date time
func GetBaseFilename(t time.Time, saveDirectory string, name string, title string, percentage string) string {
	filename := path.Join(saveDirectory, name)
	filename += "_" + fmt.Sprintf("%d_%02d_%02d_%02d_%02d_%02d_%09d",
		t.Year(), t.Month(), t.Day(),
		t.Hour(), t.Minute(), t.Second(), t.Nanosecond())
	if len(title) > 0 {
		filename += "_" + title
	}
	if len(percentage) > 0 {
		filename += "_" + percentage
	}
	return filename
}

// GetVideoFilename will return a video filename
func GetVideoFilename(t time.Time, saveDirectory string, name string, fileType string, portable bool) (filename string) {
	if portable {
		filename = GetBaseFilename(t, saveDirectory, name, "Portable", "")
	} else {
		filename = GetBaseFilename(t, saveDirectory, name, "Full", "")
	}
	filename += "." + strings.ToLower(fileType)
	return filename
}

// GetImageFilename will return an image filename
func GetImageFilename(t time.Time, saveDirectory string, name string, title string, percentage string) string {
	filename := GetBaseFilename(t, saveDirectory, name, title, percentage)
	filename += ".jpg"
	return filename
}

// GetFrameStats returns the FrameStats directly
func (v *VideoWriter) GetFrameStats() (result *FrameStats) {
	result = v.videoStats.GetFrameStats()
	return
}

// GetStats returns the FrameStats using pubsub
func (v *VideoWriter) GetStats(timeoutMs int) (result *FrameStats) {
	if v.IsDone() {
		return
	}
	result = v.videoStats.GetStats(timeoutMs)
	return
}

// GetStatsSub returns the subscriber
func (v *VideoWriter) GetStatsSub() (result *pubsubmutex.Subscriber[*FrameStats]) {
	if v.IsDone() {
		return
	}
	result = v.videoStats.GetStatsSub()
	return
}

func (v *VideoWriter) IsDone() bool {
	isDone := false
	select {
	case _, ok := <-v.cancel:
		if !ok {
			isDone = true
		}
	default:
		// not done and not ready
	}

	return isDone
}
