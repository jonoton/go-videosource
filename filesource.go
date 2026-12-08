package videosource

import (
	log "github.com/sirupsen/logrus"
	"sync"

	"gocv.io/x/gocv"
)

// FileSource is a file source
type FileSource struct {
	BaseVideo
	filename     string
	audioEnabled       bool
	hasAudio           bool
	audioFormat        AudioFormat
	audioHandler       func(AudioChunk)
	passthroughEnabled bool
	hasVideoPackets    bool
	videoParams        VideoStreamParams
	packetHandler      func(VideoPacket)
	maxDecodeFps       int
	av                 *avReader
	readMu       sync.Mutex
}

// NewFileSource creates a new FileSource
func NewFileSource(name string, filename string) *FileSource {
	f := &FileSource{
		BaseVideo: *NewBaseVideo(name, FileSourceType),
		filename:  filename,
	}
	return f
}

// SetAudioEnabled enables or disables libav audio/video demuxing.
func (f *FileSource) SetAudioEnabled(enabled bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.audioEnabled = enabled
}

// IsAudioEnabled reports whether audio capture is requested for this source.
func (f *FileSource) IsAudioEnabled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.audioEnabled
}

// HasAudio reports whether the opened file has an audio track.
func (f *FileSource) HasAudio() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hasAudio
}

// AudioFormat returns the normalized PCM format of the file's audio stream.
func (f *FileSource) AudioFormat() AudioFormat {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.audioFormat
}

// SetAudioHandler registers a callback invoked for each decoded AudioChunk.
func (f *FileSource) SetAudioHandler(handler func(AudioChunk)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.audioHandler = handler
}

// SetPacketPassthroughEnabled enables or disables emitting compressed video packets for stream-copy recording.
func (f *FileSource) SetPacketPassthroughEnabled(enabled bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.passthroughEnabled = enabled
}

// IsPacketPassthroughEnabled reports whether compressed video packet passthrough is requested.
func (f *FileSource) IsPacketPassthroughEnabled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.passthroughEnabled
}

// HasVideoPackets reports whether the opened file emits compressed video packets.
func (f *FileSource) HasVideoPackets() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hasVideoPackets
}

// VideoStreamParams returns the compressed video stream codec parameters when available.
func (f *FileSource) VideoStreamParams() VideoStreamParams {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.videoParams.Clone()
}

// SetVideoPacketHandler registers a callback invoked for each compressed VideoPacket.
func (f *FileSource) SetVideoPacketHandler(handler func(VideoPacket)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.packetHandler = handler
}

// SetMaxDecodeFps throttles YUV-to-BGR decode conversion while still emitting all compressed packets and audio.
func (f *FileSource) SetMaxDecodeFps(fps int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if fps < 0 {
		fps = 0
	}
	f.maxDecodeFps = fps
}

// Initialize implements interface
func (f *FileSource) Initialize() (ok bool) {
	f.mu.Lock()
	audioEnabled := f.audioEnabled
	passthroughEnabled := f.passthroughEnabled
	maxDecodeFps := f.maxDecodeFps
	filename := f.filename
	f.mu.Unlock()

	if audioEnabled || passthroughEnabled {
		reader, err := openAVReaderEx(filename, "", 0, audioEnabled, passthroughEnabled, maxDecodeFps)
		if err != nil {
			log.Warnf("Could not open AV capture file %s: %v", filename, err)
			return
		}
		f.mu.Lock()
		f.av = reader
		f.hasAudio = reader.HasAudio()
		f.audioFormat = reader.AudioFormat()
		f.videoParams = reader.VideoStreamParams()
		f.hasVideoPackets = passthroughEnabled && f.videoParams.IsValid()
		f.status = Connected
		f.mu.Unlock()
		ok = true
		return
	}

	gocvVideoCapture, err := gocv.VideoCaptureFile(filename)
	if err != nil {
		log.Warnf("Could not open video capture file: %s", filename)
		return
	}
	f.mu.Lock()
	f.gocvVideoCapture = gocvVideoCapture
	f.status = Connected
	f.mu.Unlock()
	ok = true
	return
}

// Cleanup implements interface
func (f *FileSource) Cleanup() {
	f.mu.Lock()
	av := f.av
	f.av = nil
	if f.gocvVideoCapture != nil {
		f.gocvVideoCapture.Close()
		f.gocvVideoCapture = nil
	}
	f.hasAudio = false
	f.audioFormat = AudioFormat{}
	f.hasVideoPackets = false
	f.videoParams = VideoStreamParams{}
	f.status = Disconnected
	f.mu.Unlock()

	if av != nil {
		av.Abort()
		f.readMu.Lock()
		av.Close()
		f.readMu.Unlock()
	}
}

// ReadImage implements interface
func (f *FileSource) ReadImage() (done bool, image Image) {
	f.mu.Lock()
	if f.status != Connected {
		f.mu.Unlock()
		done = true
		return
	}
	av := f.av
	if av != nil {
		f.mu.Unlock()
		f.readMu.Lock()
		defer f.readMu.Unlock()
		for {
			evType, img, chunk, pkt := av.ReadEvent()
			switch evType {
			case avEventVideoPacket:
				f.mu.Lock()
				handler := f.packetHandler
				f.mu.Unlock()
				if handler != nil {
					handler(pkt)
				}
			case avEventVideo:
				return false, img
			case avEventAudio:
				f.mu.Lock()
				handler := f.audioHandler
				f.mu.Unlock()
				if handler != nil {
					handler(chunk)
				}
			case avEventEOF, avEventError:
				f.mu.Lock()
				f.status = Disconnected
				f.mu.Unlock()
				return true, Image{}
			}
		}
	}
	defer f.mu.Unlock()
	if f.gocvVideoCapture == nil {
		done = true
		return
	}
	mat := gocv.NewMat()
	if !f.gocvVideoCapture.Read(&mat) || mat.Empty() {
		mat.Close()
		f.status = Disconnected
		done = true
		return
	}
	image = *NewImage(mat)
	return
}
