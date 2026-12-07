# go-videosource

Package `videosource` provides a set of tools for working with video sources (RTSP/IP cameras and video files), optional audio capture and PTS synchronization, frame buffering, image processing, and video/audio recording using [GoCV](https://gocv.io/) and FFmpeg (`libav*`).

[![Go Reference](https://pkg.go.dev/badge/github.com/jonoton/go-videosource.svg)](https://pkg.go.dev/github.com/jonoton/go-videosource)

## Build Requirements

- **GoCV / OpenCV** (`gocv.io/x/gocv`)
- **FFmpeg 5.1+ development libraries** and **`pkg-config`**: `libavformat`, `libavcodec`, `libavutil`, `libswresample`, `libswscale` (for audio/video demuxing, resampling, and AAC MP4 muxing).

## Features

- **Video Sources (`VideoSource`)**:
  - `IPCamSource`: Reads network streams (e.g., RTSP) with configurable FFmpeg capture timeouts, custom `OPENCV_FFMPEG_CAPTURE_OPTIONS`, transient frame failure tolerance, and optional audio demuxing (`SetAudioEnabled(true)`).
  - `FileSource`: Reads local video files, with optional audio demuxing (`SetAudioEnabled(true)`).
- **`VideoReader`**: Reads from a `VideoSource` at a configurable source FPS and outputs frames through a rate-matched frame buffer (`MaxOutputFps`), tracking source and output `FrameStats`. When audio is enabled and present in the source, publishes normalized 16-bit signed little-endian PCM chunks (`AudioChunk`) via `SubscribeAudio`, with `HasAudio()` and `AudioFormat()`.
- **`VideoWriter`**: Buffers and records processed frames (`ProcessedImage`) to video clips and snapshot images on trigger events or continuously. When given an `AudioFormat` (`SetAudioFormat`) and PCM chunks (`SendAudio`), muxes synchronized AAC audio into MP4 (and other AAC-compatible) recordings with automatic video-only fallback when a codec/container does not support AV muxing.
- **`Image` & `ProcessedImage`**: Reference-counted `gocv.Mat` wrappers (`go-sharedmat`) with stream PTS metadata (`PTS`, `HasPTS`, `SetPTS`), scaling, cropping, quality adjustment, and motion/object highlight overlays.
- **Rectangle Utilities**: Bounds clamping, padding, scaling, aspect-ratio adjustment, and overlap calculation.

## IPCamSource & FFmpeg Capture Options

`IPCamSource` configures `OPENCV_FFMPEG_CAPTURE_OPTIONS` using pipe-delimited `key;value` pairs when initializing the stream.

```go
ipcam := videosource.NewIPCamSource("front-cam", "rtsp://camera-ip:554/stream1")

// Set socket timeout in milliseconds (converted to stimeout in microseconds)
ipcam.SetCaptureTimeoutMs(3000)

// Set custom FFmpeg capture options (combined with stimeout via "|")
ipcam.SetCaptureOptions("rtsp_transport;tcp|err_detect;explode")

// Set how many consecutive failed frame reads are tolerated before disconnecting (default: 10)
ipcam.SetMaxFailureTolerance(10)

// Opt in to demuxing the camera's audio track (AAC, G.711 mu-law/A-law, Opus, etc.)
ipcam.SetAudioEnabled(true)

reader := videosource.NewVideoReader(ipcam, 30, 10)
audioSub := reader.SubscribeAudio(128)
defer audioSub.Unsubscribe()

images := reader.Start()
defer reader.Stop()

for img := range images {
    // Process frame...
    img.Cleanup()
}
reader.Wait()
```

### Audio Capture & Recording

- **Opt-in**: Audio capture is disabled by default (`SetAudioEnabled(false)`), preserving the existing OpenCV capture path unless enabled.
- **Normalized PCM**: Decoded camera audio is resampled to signed 16-bit little-endian interleaved PCM (`AudioChunk`) at standard rates (`16000`, `24000`, `32000`, `44100`, or `48000` Hz, mono or stereo) on the same PTS clock as video frames.
- **Recording with Audio**: Pass `reader.AudioFormat()` to `writer.SetAudioFormat(fmt)` and forward received `AudioChunk`s to `writer.SendAudio(chunk)` alongside `writer.Send(processedImg)`.

### Using `err_detect;explode`

When `err_detect;explode` is enabled, FFmpeg aborts decoding corrupted frames instead of concealing bitstream errors (which can cause grey/smeared frames), causing reads to fail for the corrupted frame:
- `IPCamSource.ReadImage()` drops single corrupted frames (`done = false`, unfilled `Image`) so `VideoReader` records them as dropped frames without tearing down the stream.
- If reading fails for `maxFailureTolerance` consecutive frames (default `10`), the source transitions to `Disconnected` and returns `done = true`.
- Always pair `err_detect;explode` with `rtsp_transport;tcp` (`rtsp_transport;tcp|err_detect;explode`) so normal UDP packet loss does not trigger frame drops.
