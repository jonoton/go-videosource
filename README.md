# go-videosource

Package `videosource` provides a set of tools for working with video sources (RTSP/IP cameras and video files), optional audio capture and PTS synchronization, compressed video packet passthrough, decode throttling, frame buffering, image processing, and video/audio recording (with optional hardware encoding and async portable transcoding) using [GoCV](https://gocv.io/) and FFmpeg (`libav*`).

[![Go Reference](https://pkg.go.dev/badge/github.com/jonoton/go-videosource.svg)](https://pkg.go.dev/github.com/jonoton/go-videosource)

## Build Requirements

- **GoCV / OpenCV** (`gocv.io/x/gocv`)
- **FFmpeg 5.1+ development libraries** and **`pkg-config`**: `libavformat`, `libavcodec`, `libavutil`, `libswresample`, `libswscale` (for audio/video demuxing, resampling, packet remuxing, and AAC MP4 muxing).

## Features

- **Video Sources (`VideoSource`)**:
  - `IPCamSource`: Reads network streams (e.g., RTSP) with configurable FFmpeg capture timeouts, custom `OPENCV_FFMPEG_CAPTURE_OPTIONS`, transient frame failure tolerance, optional audio demuxing (`SetAudioEnabled(true)`), optional compressed video packet passthrough (`SetPacketPassthroughEnabled(true)`), and optional decode throttling (`SetMaxDecodeFps(fps)`).
  - `FileSource`: Reads local video files, with optional audio demuxing (`SetAudioEnabled(true)`), compressed packet passthrough (`SetPacketPassthroughEnabled(true)`), and decode throttling (`SetMaxDecodeFps(fps)`).
- **`VideoReader`**: Reads from a `VideoSource` at a configurable source FPS and outputs frames through a rate-matched frame buffer (`MaxOutputFps`) with nanosecond-precision pacing, tracking source and output `FrameStats`.
  - When audio is enabled and present in the source, publishes normalized 16-bit signed little-endian PCM chunks (`AudioChunk`) via `SubscribeAudio`, with `HasAudio()` and `AudioFormat()`.
  - When packet passthrough is enabled and supported by the source, publishes raw compressed `VideoPacket`s via `SubscribeVideoPackets`, with `HasVideoPackets()` and `VideoStreamParams()`.
  - Supports `SetPacketPassthroughEnabled(true)` and `SetMaxDecodeFps(fps)` on sources implementing `PacketVideoSource` / `DecodeThrottleSource`.
- **`VideoWriter`**: Buffers and records processed frames (`ProcessedImage`) or raw compressed packets (`VideoPacket`) to video clips and snapshot images on trigger events (`Trigger()`, non-blocking/coalesced) or continuously:
  - **Stream-Copy Passthrough**: Enable with `SetPassthrough(true)`, supply `SetVideoStreamParams(params)`, and forward `VideoPacket`s with `SendVideoPacket(pkt)` for zero-reencode H.264/HEVC remuxing (`hvc1` MP4 tagging for Apple/Safari playback, GOP-aligned pre-roll, sequence-gap keyframe resync via `VideoPacket.Seq`, PTS-accurate keyframe segment rotation, direct `_Portable` output when `portableOnly` is true, and automatic encode fallback with recovery).
  - **Synchronized AAC Audio**: Pass `AudioFormat` (`SetAudioFormat`) and PCM chunks (`SendAudio`) to mux synchronized AAC audio into MP4 (and other AAC-compatible) recordings, both in passthrough and encoded modes, with automatic video-only fallback when a codec/container does not support AV muxing.
  - **Hardware Encoding**: Enable `SetHardwareEncode(true)` to probe hardware encoders (NVENC, VideoToolbox, QuickSync) with automatic software fallback.
  - **Async Portable Transcoding**: When `portableOnly` is false, enable `SetAsyncPortable(true)` to generate the smaller `_Portable` copy asynchronously after the `_Full` clip closes (using YUV-to-YUV scaling and audio stream-copy) instead of running two live encoders concurrently. Call `CancelPortableTranscodes()` (or use `TranscodePortableFileWithContext`) to abort queued/active transcodes promptly on shutdown.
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

// Opt in to raw compressed video packets and throttle YUV->BGR decoding to 10 FPS
ipcam.SetPacketPassthroughEnabled(true)
ipcam.SetMaxDecodeFps(10)

// Match maxOutputFps to maxDecodeFps (with maxSourceFps >= maxDecodeFps) so decoded frames are not duplicated
reader := videosource.NewVideoReader(ipcam, 12, 10)
audioSub := reader.SubscribeAudio(128)
defer audioSub.Unsubscribe()
pktSub := reader.SubscribeVideoPackets(256)
defer pktSub.Unsubscribe()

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
- **Recording with Audio**: Pass `reader.AudioFormat()` to `writer.SetAudioFormat(fmt)` and forward received `AudioChunk`s to `writer.SendAudio(chunk)` alongside `writer.Send(processedImg)` (or `writer.SendVideoPacket(pkt)`).

### Packet Passthrough, Decode Throttling & High-FPS Recording

- **Zero-Reencode Remuxing**: When `SetPacketPassthroughEnabled(true)` is set on the source/reader, `VideoReader` emits sequenced raw `VideoPacket`s (`Seq`) on the same stream PTS clock as decoded `Image`s and `AudioChunk`s. Configure `VideoWriter` with `writer.SetPassthrough(true)` and `writer.SetVideoStreamParams(reader.VideoStreamParams())`, then forward packets via `writer.SendVideoPacket(pkt)`. Clips start cleanly on keyframes with GOP-aligned pre-roll, tag HEVC MP4s as `hvc1` for Apple/Safari playback, resync at the next keyframe if a sequence gap is detected, and rotate continuous segments on keyframes.
- **Decode Throttling (`SetMaxDecodeFps`)**: When the FFmpeg demuxer is active (`SetPacketPassthroughEnabled(true)` or `SetAudioEnabled(true)`), setting `SetMaxDecodeFps(fps)` skips YUV-to-BGR24 conversion (`sws_scale`) and BGR frame copies for frames exceeding `fps` while still keeping H.264/HEVC decoder reference frames valid and emitting 100% of compressed `VideoPacket`s and `AudioChunk`s at full camera FPS. Only set `maxDecodeFps` lower than the recording FPS when all recorders use passthrough.
- **Hardware Encode & Async Portable**: For encoded recordings (or `_Portable` copies alongside passthrough `_Full` clips), `writer.SetHardwareEncode(true)` probes NVENC, VideoToolbox, and QuickSync before falling back to software encoding, and `writer.SetAsyncPortable(true)` defers `_Portable` transcoding to a serialized background worker after each `_Full` file closes (`writer.CancelPortableTranscodes()` and `TranscodePortableFileWithContext` abort in-progress/queued transcodes cleanly on shutdown).

### Using `err_detect;explode`

When `err_detect;explode` is enabled, FFmpeg aborts decoding corrupted frames instead of concealing bitstream errors (which can cause grey/smeared frames), causing reads to fail for the corrupted frame:
- `IPCamSource.ReadImage()` drops single corrupted frames (`done = false`, unfilled `Image`) so `VideoReader` records them as dropped frames without tearing down the stream.
- If reading fails for `maxFailureTolerance` consecutive frames (default `10`), the source transitions to `Disconnected` and returns `done = true`.
- Always pair `err_detect;explode` with `rtsp_transport;tcp` (`rtsp_transport;tcp|err_detect;explode`) so normal UDP packet loss does not trigger frame drops.
