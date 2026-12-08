package videosource

import (
	"context"
	"sync"
	"time"

	"github.com/jonoton/go-framebuffer"
	"github.com/jonoton/go-pubsubmutex"
	log "github.com/sirupsen/logrus"
)

const topicReaderAudio = "topic-reader-audio"
const topicReaderVideoPackets = "topic-reader-video-packets"

// VideoReader reads a VideoSource
type VideoReader struct {
	videoSource   VideoSource
	sourceStats   VideoStats
	outputStats   VideoStats
	audioPubsub      pubsubmutex.PubSub
	audioMu          sync.RWMutex
	hasAudio         bool
	audioFormat      AudioFormat
	packetPubsub     pubsubmutex.PubSub
	packetMu         sync.RWMutex
	hasVideoPackets  bool
	videoParams      VideoStreamParams
	maxDecodeFps     int
	done          chan bool
	cancel        chan bool
	cancelOnce    sync.Once
	MaxSourceFps  int
	MaxOutputFps  int
	Quality       int
	Speed         float64
	DropTimeoutMs int
}

// NewVideoReader creates a new VideoReader
func NewVideoReader(videoSource VideoSource, maxSourceFps int, maxOutputFps int) *VideoReader {
	if videoSource == nil || maxSourceFps <= 0 || maxOutputFps <= 0 {
		return nil
	}
	v := &VideoReader{
		videoSource:   videoSource,
		sourceStats:   *NewVideoStats(),
		outputStats:   *NewVideoStats(),
		audioPubsub:   *pubsubmutex.NewPubSub(),
		packetPubsub:  *pubsubmutex.NewPubSub(),
		done:          make(chan bool),
		cancel:        make(chan bool),
		MaxSourceFps:  maxSourceFps,
		MaxOutputFps:  maxOutputFps,
		Quality:       100,
		Speed:         1.0,
		DropTimeoutMs: 250,
	}
	pubsubmutex.RegisterTopic[AudioChunk](&v.audioPubsub, topicReaderAudio, pubsubmutex.TopicConfig{AllowDropping: true})
	pubsubmutex.RegisterTopic[VideoPacket](&v.packetPubsub, topicReaderVideoPackets, pubsubmutex.TopicConfig{AllowDropping: true})
	return v
}

// SetQuality sets the Image quality
func (v *VideoReader) SetQuality(percent int) {
	if percent > 0 && percent < 100 {
		v.Quality = percent
	}
}

// SetSpeed sets the speed of playback. Must be set prior to start.
func (v *VideoReader) SetSpeed(speed float64) {
	if speed <= 0.0 {
		speed = 1.0
	}
	v.Speed = speed
}

// HasAudio reports whether the initialized source provides an audio stream.
func (v *VideoReader) HasAudio() bool {
	v.audioMu.RLock()
	defer v.audioMu.RUnlock()
	return v.hasAudio
}

// AudioFormat returns the normalized PCM audio format when HasAudio is true.
func (v *VideoReader) AudioFormat() AudioFormat {
	v.audioMu.RLock()
	defer v.audioMu.RUnlock()
	return v.audioFormat
}

// SubscribeAudio subscribes to decoded AudioChunks emitted by the source.
func (v *VideoReader) SubscribeAudio(bufferSize int) (result *pubsubmutex.Subscriber[AudioChunk]) {
	if bufferSize <= 0 {
		bufferSize = 64
	}
	r, err := pubsubmutex.Subscribe[AudioChunk](&v.audioPubsub, topicReaderAudio, v.audioPubsub.GetUniqueSubscriberID(), bufferSize)
	if err == nil && r != nil {
		result = r
	}
	return
}

// SetPacketPassthroughEnabled enables or disables compressed video packet emission on the underlying source.
func (v *VideoReader) SetPacketPassthroughEnabled(enabled bool) {
	if pktSrc, ok := v.videoSource.(PacketVideoSource); ok {
		pktSrc.SetPacketPassthroughEnabled(enabled)
	}
}

// SetMaxDecodeFps throttles YUV-to-BGR decode conversion on the underlying source while preserving full packet rate.
func (v *VideoReader) SetMaxDecodeFps(fps int) {
	if fps < 0 {
		fps = 0
	}
	v.packetMu.Lock()
	v.maxDecodeFps = fps
	v.packetMu.Unlock()
	if decSrc, ok := v.videoSource.(DecodeThrottleSource); ok {
		decSrc.SetMaxDecodeFps(fps)
	}
}

// HasVideoPackets reports whether the initialized source emits compressed video packets.
func (v *VideoReader) HasVideoPackets() bool {
	v.packetMu.RLock()
	defer v.packetMu.RUnlock()
	return v.hasVideoPackets
}

// VideoStreamParams returns the compressed video stream codec parameters when HasVideoPackets is true.
func (v *VideoReader) VideoStreamParams() VideoStreamParams {
	v.packetMu.RLock()
	defer v.packetMu.RUnlock()
	return v.videoParams.Clone()
}

// SubscribeVideoPackets subscribes to compressed VideoPackets emitted by the source.
func (v *VideoReader) SubscribeVideoPackets(bufferSize int) (result *pubsubmutex.Subscriber[VideoPacket]) {
	if bufferSize <= 0 {
		bufferSize = 512
	}
	r, err := pubsubmutex.Subscribe[VideoPacket](&v.packetPubsub, topicReaderVideoPackets, v.packetPubsub.GetUniqueSubscriberID(), bufferSize)
	if err == nil && r != nil {
		result = r
	}
	return
}

func (v *VideoReader) getTickDuration(fps int) time.Duration {
	tick := 5 * time.Millisecond
	if fps > 0 {
		tick = time.Second / time.Duration(fps)
		if v.Speed != 0.0 && v.Speed != 1.0 {
			tick = time.Duration(float64(tick) / v.Speed)
		}
		if tick < time.Millisecond {
			tick = time.Millisecond
		}
	}
	return tick
}

// Start runs the processes
func (v *VideoReader) Start() <-chan Image {
	images := make(chan Image)
	go func() {
		if avSrc, ok := v.videoSource.(AudioVideoSource); ok {
			avSrc.SetAudioHandler(func(chunk AudioChunk) {
				pubsubmutex.Publish(&v.audioPubsub, pubsubmutex.Message[AudioChunk]{
					Topic: topicReaderAudio,
					Data:  chunk,
				})
			})
		}
		if pktSrc, ok := v.videoSource.(PacketVideoSource); ok {
			pktSrc.SetVideoPacketHandler(func(pkt VideoPacket) {
				pubsubmutex.Publish(&v.packetPubsub, pubsubmutex.Message[VideoPacket]{
					Topic: topicReaderVideoPackets,
					Data:  pkt,
				})
			})
		}
		if !v.videoSource.Initialize() {
			log.Warnln("VideoReader could not initialize", v.videoSource.GetName())
		} else {
			if avSrc, ok := v.videoSource.(AudioVideoSource); ok {
				v.audioMu.Lock()
				v.hasAudio = avSrc.HasAudio()
				v.audioFormat = avSrc.AudioFormat()
				v.audioMu.Unlock()
			}
			if pktSrc, ok := v.videoSource.(PacketVideoSource); ok {
				v.packetMu.Lock()
				v.hasVideoPackets = pktSrc.HasVideoPackets()
				v.videoParams = pktSrc.VideoStreamParams()
				v.packetMu.Unlock()
			}
		}
		inFps := v.MaxSourceFps
		readFps := inFps
		v.packetMu.RLock()
		decFps := v.maxDecodeFps
		v.packetMu.RUnlock()
		if fs, ok := v.videoSource.(*FileSource); ok && (fs.IsAudioEnabled() || fs.IsPacketPassthroughEnabled()) && decFps > 0 && decFps < readFps {
			// FileSource decodes at maxDecodeFps in media time; pace reads to match so replay runs at 1x speed.
			readFps = decFps
		}
		outFps := v.MaxOutputFps
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		frameBuffer := framebuffer.NewBuffer(ctx, uint(outFps),
			framebuffer.WithStaleFrameTolerance[*Image](time.Second))
		if v.Speed != 0.0 && v.Speed != 1.0 {
			frameBuffer.SetSpeed(v.Speed)
		}

		v.outputStats.Start()

		go func() {
			v.sourceStats.Start()
			tick := time.NewTicker(v.getTickDuration(readFps))
			addedFrames := 0
			cancelled := false
		SourceLoop:
			for {
				select {
				case <-tick.C:
					done, image := v.videoSource.ReadImage()
					if done {
						image.Cleanup()
						log.Infoln("Done source", v.videoSource.GetName())
						break SourceLoop
					}
					if image.IsFilled() {
						img := image
						if v.Quality > 0 && v.Quality < 100 {
							img = image.ChangeQuality(v.Quality)
							image.Cleanup()
						}
						frameBuffer.AddFrame(&img)
						addedFrames++
						v.sourceStats.AddAccepted()
					} else {
						image.Cleanup()
						v.sourceStats.AddDropped()
					}
				case <-v.cancel:
					cancelled = true
					break SourceLoop
				}
			}
			tick.Stop()
			if !cancelled && addedFrames > 0 {
				frameBuffer.Drain()
			}
			frameBuffer.Close()
		}()

		for img := range frameBuffer.Frames() {
			if img == nil {
				v.outputStats.AddDropped()
				continue
			}
			if img.IsFilled() {
				select {
				case images <- *img:
					v.outputStats.AddAccepted()
				case <-v.cancel:
					img.Cleanup()
					v.outputStats.AddDropped()
				case <-time.After(time.Duration(v.DropTimeoutMs) * time.Millisecond):
					img.Cleanup()
					v.outputStats.AddDropped()
				}
			} else {
				img.Cleanup()
				v.outputStats.AddDropped()
			}
		}

		v.videoSource.Cleanup()
		v.audioMu.Lock()
		v.hasAudio = false
		v.audioFormat = AudioFormat{}
		v.audioMu.Unlock()
		v.audioPubsub.Close()
		v.packetMu.Lock()
		v.hasVideoPackets = false
		v.videoParams = VideoStreamParams{}
		v.packetMu.Unlock()
		v.packetPubsub.Close()
		v.outputStats.Close()
		v.sourceStats.Close()
		close(images)
		close(v.done)
	}()

	return images
}

// Stop will stop the processes
func (v *VideoReader) Stop() {
	v.cancelOnce.Do(func() {
		close(v.cancel)
	})
}

// Wait for done
func (v *VideoReader) Wait() {
	<-v.done
}

func (v *VideoReader) GetSourceType() SourceType {
	return v.videoSource.GetSourceType()
}

func (v *VideoReader) GetConnectionStatus() ConnectionStatus {
	return v.videoSource.GetConnectionStatus()
}

// GetFrameStatsSource returns the FrameStats directly
func (v *VideoReader) GetFrameStatsSource() (result *FrameStats) {
	result = v.sourceStats.GetFrameStats()
	return
}

// GetStatsSource returns the FrameStats using pubsub
func (v *VideoReader) GetStatsSource(timeoutMs int) (result *FrameStats) {
	result = v.sourceStats.GetStats(timeoutMs)
	return
}

// GetSourceStatsSub returns the subscriber
func (v *VideoReader) GetSourceStatsSub() (result *pubsubmutex.Subscriber[*FrameStats]) {
	result = v.sourceStats.GetStatsSub()
	return
}

// GetFrameStatsOutput returns the FrameStats directly
func (v *VideoReader) GetFrameStatsOutput() (result *FrameStats) {
	result = v.outputStats.GetFrameStats()
	return
}

// GetStatsOutput returns the FrameStats using pubsub
func (v *VideoReader) GetStatsOutput(timeoutMs int) (result *FrameStats) {
	result = v.outputStats.GetStats(timeoutMs)
	return
}

// GetOutputStatsSub returns the subscriber
func (v *VideoReader) GetOutputStatsSub() (result *pubsubmutex.Subscriber[*FrameStats]) {
	result = v.outputStats.GetStatsSub()
	return
}
