package videosource

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"

	"gocv.io/x/gocv"
)

var ffmpegCaptureMu sync.Mutex

// IPCamSource is a ipcam source
type IPCamSource struct {
	BaseVideo
	url                 string
	captureTimeoutMs    int
	captureOptions      string
	consecutiveFailures int
	maxFailureTolerance int

	audioEnabled       bool
	hasAudio           bool
	audioFormat        AudioFormat
	audioHandler       func(AudioChunk)
	passthroughEnabled bool
	hasVideoPackets    bool
	videoParams        VideoStreamParams
	packetHandler      func(VideoPacket)
	maxDecodeFps       int

	av          *avReader
	demuxStop   chan struct{}
	demuxDone   chan struct{}
	frameNotify chan struct{}
	latestMu    sync.Mutex
	latestImg   *Image
	demuxEOF    bool
}

// NewIPCamSource creates a new IPCamSource
func NewIPCamSource(name string, url string) *IPCamSource {
	i := &IPCamSource{
		BaseVideo:           *NewBaseVideo(name, IPCamSourceType),
		url:                 url,
		captureTimeoutMs:    0,
		captureOptions:      "",
		consecutiveFailures: 0,
		maxFailureTolerance: 10,
	}
	return i
}

func (i *IPCamSource) SetCaptureTimeoutMs(captureTimeoutMs int) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.captureTimeoutMs = captureTimeoutMs
}

func (i *IPCamSource) SetCaptureOptions(options string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.captureOptions = options
}

func (i *IPCamSource) SetMaxFailureTolerance(tolerance int) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.maxFailureTolerance = tolerance
}

// SetAudioEnabled enables or disables single-connection libav audio/video demuxing.
func (i *IPCamSource) SetAudioEnabled(enabled bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.audioEnabled = enabled
}

// IsAudioEnabled reports whether audio capture is requested for this source.
func (i *IPCamSource) IsAudioEnabled() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.audioEnabled
}

// HasAudio reports whether the connected camera stream provides an audio track.
func (i *IPCamSource) HasAudio() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.hasAudio
}

// AudioFormat returns the normalized PCM format of the camera's audio stream.
func (i *IPCamSource) AudioFormat() AudioFormat {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.audioFormat
}

// SetAudioHandler registers a callback invoked for each decoded AudioChunk.
func (i *IPCamSource) SetAudioHandler(handler func(AudioChunk)) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.audioHandler = handler
}

// SetPacketPassthroughEnabled enables or disables emitting compressed video packets for stream-copy recording.
func (i *IPCamSource) SetPacketPassthroughEnabled(enabled bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.passthroughEnabled = enabled
}

// IsPacketPassthroughEnabled reports whether compressed video packet passthrough is requested.
func (i *IPCamSource) IsPacketPassthroughEnabled() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.passthroughEnabled
}

// HasVideoPackets reports whether the connected camera stream emits compressed video packets.
func (i *IPCamSource) HasVideoPackets() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.hasVideoPackets
}

// VideoStreamParams returns the compressed video stream codec parameters when available.
func (i *IPCamSource) VideoStreamParams() VideoStreamParams {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.videoParams.Clone()
}

// SetVideoPacketHandler registers a callback invoked for each compressed VideoPacket.
func (i *IPCamSource) SetVideoPacketHandler(handler func(VideoPacket)) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.packetHandler = handler
}

// SetMaxDecodeFps throttles YUV-to-BGR decode conversion while still emitting all compressed packets and audio.
func (i *IPCamSource) SetMaxDecodeFps(fps int) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if fps < 0 {
		fps = 0
	}
	i.maxDecodeFps = fps
}

// Initialize implements interface
func (i *IPCamSource) Initialize() (ok bool) {
	i.mu.Lock()
	if i.status == Connected {
		i.mu.Unlock()
		log.Infof("Already connected. Skipping.")
		return
	}
	if i.status == Connecting {
		i.mu.Unlock()
		log.Infof("Already connecting. Skipping.")
		return
	}
	i.status = Connecting
	timeoutMs := i.captureTimeoutMs
	captureOpts := i.captureOptions
	url := i.url
	audioEnabled := i.audioEnabled
	passthroughEnabled := i.passthroughEnabled
	maxDecodeFps := i.maxDecodeFps
	maxTol := i.maxFailureTolerance
	if maxTol <= 0 {
		maxTol = 10
	}
	i.mu.Unlock()

	if audioEnabled || passthroughEnabled {
		effectiveOpts := captureOpts
		if effectiveOpts == "" {
			ffmpegCaptureMu.Lock()
			if envOpts, okEnv := os.LookupEnv("OPENCV_FFMPEG_CAPTURE_OPTIONS"); okEnv && envOpts != "" {
				effectiveOpts = envOpts
			}
			ffmpegCaptureMu.Unlock()
		}
		reader, err := openAVReaderEx(url, effectiveOpts, timeoutMs, audioEnabled, passthroughEnabled, maxDecodeFps)
		i.mu.Lock()
		defer i.mu.Unlock()
		if err != nil {
			i.status = Disconnected
			i.hasAudio = false
			i.audioFormat = AudioFormat{}
			i.hasVideoPackets = false
			i.videoParams = VideoStreamParams{}
			log.Warnf("Could not open AV capture url %s: %v", url, err)
			return
		}
		i.av = reader
		i.hasAudio = reader.HasAudio()
		i.audioFormat = reader.AudioFormat()
		i.videoParams = reader.VideoStreamParams()
		i.hasVideoPackets = passthroughEnabled && i.videoParams.IsValid()
		i.consecutiveFailures = 0
		i.status = Connected

		i.latestMu.Lock()
		if i.latestImg != nil {
			i.latestImg.Cleanup()
			i.latestImg = nil
		}
		i.demuxEOF = false
		i.latestMu.Unlock()

		stopCh := make(chan struct{})
		doneCh := make(chan struct{})
		notifyCh := make(chan struct{}, 1)
		i.demuxStop = stopCh
		i.demuxDone = doneCh
		i.frameNotify = notifyCh
		go i.runAVDemux(reader, maxTol, stopCh, doneCh, notifyCh)
		ok = true
		return
	}

	ffmpegCaptureMu.Lock()
	origEnv, hadEnv := os.LookupEnv("OPENCV_FFMPEG_CAPTURE_OPTIONS")

	var opts []string
	if timeoutMs > 0 {
		// Set ffmpeg timeout in microseconds
		opts = append(opts, fmt.Sprintf("stimeout;%d", timeoutMs*1000))
	}
	if captureOpts != "" {
		opts = append(opts, captureOpts)
	} else if hadEnv && origEnv != "" {
		opts = append(opts, origEnv)
	}
	if len(opts) > 0 {
		os.Setenv("OPENCV_FFMPEG_CAPTURE_OPTIONS", strings.Join(opts, "|"))
	}
	gocvVideoCapture, err := gocv.VideoCaptureFile(url)

	// Restore original process environment immediately to prevent cross-camera bleed
	if hadEnv {
		os.Setenv("OPENCV_FFMPEG_CAPTURE_OPTIONS", origEnv)
	} else {
		os.Unsetenv("OPENCV_FFMPEG_CAPTURE_OPTIONS")
	}
	ffmpegCaptureMu.Unlock()

	i.mu.Lock()
	defer i.mu.Unlock()
	if err != nil {
		i.status = Disconnected
		log.Warnf("Could not open video capture url: %s", url)
		return
	}
	i.gocvVideoCapture = gocvVideoCapture
	i.consecutiveFailures = 0
	i.status = Connected
	ok = true
	return
}

func notifyFrameAvailable(ch chan struct{}) {
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (i *IPCamSource) runAVDemux(reader *avReader, maxTol int, stopCh <-chan struct{}, doneCh chan<- struct{}, notifyCh chan struct{}) {
	defer func() {
		notifyFrameAvailable(notifyCh)
		close(doneCh)
	}()
	failures := 0
	for {
		select {
		case <-stopCh:
			return
		default:
		}
		evType, img, chunk, pkt := reader.ReadEvent()
		switch evType {
		case avEventVideoPacket:
			failures = 0
			i.mu.Lock()
			handler := i.packetHandler
			i.mu.Unlock()
			if handler != nil {
				handler(pkt)
			}
		case avEventVideo:
			failures = 0
			if img.IsFilled() {
				imgCopy := img
				i.latestMu.Lock()
				if i.latestImg != nil {
					i.latestImg.Cleanup()
				}
				i.latestImg = &imgCopy
				i.latestMu.Unlock()
				notifyFrameAvailable(notifyCh)
			} else {
				img.Cleanup()
			}
		case avEventAudio:
			failures = 0
			i.mu.Lock()
			handler := i.audioHandler
			i.mu.Unlock()
			if handler != nil {
				handler(chunk)
			}
		case avEventEOF:
			i.latestMu.Lock()
			i.demuxEOF = true
			i.latestMu.Unlock()
			return
		case avEventError:
			failures++
			if failures >= maxTol {
				i.latestMu.Lock()
				i.demuxEOF = true
				i.latestMu.Unlock()
				return
			}
		}
	}
}

// Cleanup implements interface
func (i *IPCamSource) Cleanup() {
	i.mu.Lock()
	av := i.av
	stopCh := i.demuxStop
	doneCh := i.demuxDone
	i.av = nil
	i.demuxStop = nil
	i.demuxDone = nil
	i.frameNotify = nil
	if i.gocvVideoCapture != nil {
		i.gocvVideoCapture.Close()
		i.gocvVideoCapture = nil
	}
	i.hasAudio = false
	i.audioFormat = AudioFormat{}
	i.hasVideoPackets = false
	i.videoParams = VideoStreamParams{}
	i.status = Disconnected
	i.mu.Unlock()

	if stopCh != nil {
		close(stopCh)
	}
	if av != nil {
		av.Abort()
	}
	if doneCh != nil {
		<-doneCh
	}
	if av != nil {
		av.Close()
	}
	i.latestMu.Lock()
	if i.latestImg != nil {
		i.latestImg.Cleanup()
		i.latestImg = nil
	}
	i.demuxEOF = false
	i.latestMu.Unlock()
}

// ReadImage implements interface
func (i *IPCamSource) ReadImage() (done bool, image Image) {
	i.mu.Lock()
	if i.status != Connected {
		i.mu.Unlock()
		done = true
		return
	}
	if i.av != nil {
		stopCh := i.demuxStop
		notifyCh := i.frameNotify
		maxDecodeFps := i.maxDecodeFps
		i.mu.Unlock()

		popLatest := func() (eof bool, img Image, ok bool) {
			i.latestMu.Lock()
			if i.latestImg != nil {
				img = *i.latestImg
				i.latestImg = nil
				i.latestMu.Unlock()
				return false, img, true
			}
			eof = i.demuxEOF
			i.latestMu.Unlock()
			if eof {
				i.mu.Lock()
				i.status = Disconnected
				i.mu.Unlock()
				return true, Image{}, true
			}
			return false, Image{}, false
		}

		if eof, img, ok := popLatest(); ok {
			return eof, img
		}

		waitTimeout := avReadWaitTimeout(maxDecodeFps)
		timer := time.NewTimer(waitTimeout)
		defer timer.Stop()

		select {
		case <-stopCh:
			return true, Image{}
		case <-notifyCh:
			eof, img, _ := popLatest()
			return eof, img
		case <-timer.C:
			eof, img, _ := popLatest()
			return eof, img
		}
	}
	defer i.mu.Unlock()

	if i.gocvVideoCapture == nil {
		done = true
		return
	}
	mat := gocv.NewMat()
	done = false
	if ok := i.gocvVideoCapture.Read(&mat); !ok || mat.Empty() {
		mat.Close()
		i.consecutiveFailures++
		maxTolerance := i.maxFailureTolerance
		if maxTolerance <= 0 {
			maxTolerance = 10
		}
		if i.consecutiveFailures >= maxTolerance {
			i.status = Disconnected
			done = true
		}
		return
	}
	i.consecutiveFailures = 0
	image = *NewImage(mat)
	return
}

func avReadWaitTimeout(maxDecodeFps int) time.Duration {
	waitTimeout := 250 * time.Millisecond
	if maxDecodeFps > 0 {
		interval := time.Second / time.Duration(maxDecodeFps)
		if candidate := interval + 250*time.Millisecond; candidate > waitTimeout {
			waitTimeout = candidate
		}
		if waitTimeout > 1500*time.Millisecond {
			waitTimeout = 1500 * time.Millisecond
		}
	}
	return waitTimeout
}
