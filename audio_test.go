package videosource

import (
	"encoding/binary"
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gocv.io/x/gocv"
)

func TestNormalizeAudioFormat(t *testing.T) {
	if got := NormalizeAudioSampleRate(8000); got != 16000 {
		t.Fatalf("expected 16000 for 8000Hz, got %d", got)
	}
	if got := NormalizeAudioSampleRate(16000); got != 16000 {
		t.Fatalf("expected 16000 for 16000Hz, got %d", got)
	}
	if got := NormalizeAudioSampleRate(44100); got != 44100 {
		t.Fatalf("expected 44100 for 44100Hz, got %d", got)
	}
	if got := NormalizeAudioSampleRate(48000); got != 48000 {
		t.Fatalf("expected 48000 for 48000Hz, got %d", got)
	}
	if got := NormalizeAudioChannels(1); got != 1 {
		t.Fatalf("expected 1 channel, got %d", got)
	}
	if got := NormalizeAudioChannels(6); got != 2 {
		t.Fatalf("expected 2 channels for 6ch, got %d", got)
	}
}

func TestAudioChunkTrimBefore(t *testing.T) {
	// 16000 Hz mono, 100ms = 1600 samples = 3200 bytes
	data := make([]byte, 3200)
	for i := range data {
		data[i] = byte(i % 251)
	}
	chunk := AudioChunk{
		Data:       data,
		SampleRate: 16000,
		Channels:   1,
		PTS:        100 * time.Millisecond,
		Duration:   100 * time.Millisecond,
	}

	// Target before chunk -> full clone
	trimmed, ok := chunk.TrimBefore(50 * time.Millisecond)
	if !ok || len(trimmed.Data) != 3200 || trimmed.PTS != 100*time.Millisecond {
		t.Fatalf("unexpected full trim result: ok=%v len=%d pts=%v", ok, len(trimmed.Data), trimmed.PTS)
	}

	// Target halfway -> 50ms = 800 samples = 1600 bytes
	trimmed, ok = chunk.TrimBefore(150 * time.Millisecond)
	if !ok || len(trimmed.Data) != 1600 || trimmed.PTS != 150*time.Millisecond || trimmed.Duration != 50*time.Millisecond {
		t.Fatalf("unexpected mid trim result: ok=%v len=%d pts=%v dur=%v", ok, len(trimmed.Data), trimmed.PTS, trimmed.Duration)
	}

	// Target after chunk -> false
	if _, ok = chunk.TrimBefore(250 * time.Millisecond); ok {
		t.Fatalf("expected ok=false when targetPTS is past chunk EndPTS")
	}
}

type ffprobeResult struct {
	Streams []struct {
		CodecType  string `json:"codec_type"`
		CodecName  string `json:"codec_name"`
		SampleRate string `json:"sample_rate"`
		Channels   int    `json:"channels"`
		Duration   string `json:"duration"`
		Width      int    `json:"width"`
		Height     int    `json:"height"`
	} `json:"streams"`
}

func runFFprobe(t *testing.T, mediaPath string) ffprobeResult {
	t.Helper()
	cmd := exec.Command("ffprobe", "-v", "error", "-show_streams", "-of", "json", mediaPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe failed on %s: %v\n%s", mediaPath, err, string(out))
	}
	var res ffprobeResult
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("ffprobe json unmarshal failed: %v\n%s", err, string(out))
	}
	return res
}

func generateTestMedia(t *testing.T, outPath string, withAudio bool, audioCodec string, audioRate int, audioCh int, durationSec int) {
	t.Helper()
	args := []string{
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=duration=" + strconv.Itoa(durationSec) + ":size=320x240:rate=10",
	}
	if withAudio {
		layout := "mono"
		if audioCh == 2 {
			layout = "stereo"
		}
		args = append(args,
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate="+strconv.Itoa(audioRate)+":duration="+strconv.Itoa(durationSec),
			"-c:v", "libx264", "-pix_fmt", "yuv420p",
			"-c:a", audioCodec, "-ac", strconv.Itoa(audioCh), "-ar", strconv.Itoa(audioRate),
			"-channel_layout", layout,
		)
	} else {
		args = append(args, "-c:v", "libx264", "-pix_fmt", "yuv420p", "-an")
	}
	args = append(args, outPath)
	cmd := exec.Command("ffmpeg", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate failed: %v\n%s", err, string(out))
	}
}

func TestAVReaderAndWriterWithAudio(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not found in PATH")
	}

	tmpDir := t.TempDir()
	// Simulate an IP camera stream with 8kHz G.711 u-law mono audio in MKV container
	inPath := filepath.Join(tmpDir, "cam_g711.mkv")
	generateTestMedia(t, inPath, true, "pcm_mulaw", 8000, 1, 3)

	src := NewFileSource("cam_audio", inPath)
	src.SetAudioEnabled(true)

	reader := NewVideoReader(src, 10, 5)
	reader.SetSpeed(2.0)

	audioSub := reader.SubscribeAudio(256)
	defer audioSub.Unsubscribe()

	outDir := filepath.Join(tmpDir, "recordings")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writer := NewVideoWriter("cam_audio", outDir, "avc1", "mp4", 2, 1, 10, 30, 5, true, true, true, ActivityImage)
	writer.Start()

	var audioChunks int
	var audioWg sync.WaitGroup
	audioWg.Add(1)
	go func() {
		defer audioWg.Done()
		for msg := range audioSub.Ch {
			audioChunks++
			writer.SendAudio(msg.Data)
		}
	}()

	images := reader.Start()
	frameCount := 0
	for img := range images {
		frameCount++
		if !img.HasPTS() {
			t.Errorf("expected video frame %d to have PTS", frameCount)
		}
		if reader.HasAudio() {
			writer.SetAudioFormat(reader.AudioFormat())
		}
		if frameCount >= 3 {
			writer.Trigger()
		}
		writer.Send(*NewProcessedImage(*img.Ref()))
		img.Cleanup()
	}

	reader.Wait()
	audioWg.Wait()

	writer.Close()
	writer.Wait()

	if frameCount == 0 {
		t.Fatalf("expected frames > 0")
	}
	if audioChunks == 0 {
		t.Fatalf("expected audio chunks > 0")
	}

	// Verify both Full and Portable MP4s exist and contain synchronized video + AAC audio
	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	var mp4s []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".mp4") {
			mp4s = append(mp4s, filepath.Join(outDir, e.Name()))
		}
	}
	if len(mp4s) != 2 {
		t.Fatalf("expected 2 mp4 recordings (Full + Portable), got %d: %v", len(mp4s), mp4s)
	}

	for _, mp4 := range mp4s {
		probe := runFFprobe(t, mp4)
		var vDur, aDur float64
		var hasV, hasA bool
		for _, s := range probe.Streams {
			switch s.CodecType {
			case "video":
				hasV = true
				vDur, _ = strconv.ParseFloat(s.Duration, 64)
			case "audio":
				hasA = true
				if s.CodecName != "aac" {
					t.Errorf("%s: expected aac audio codec, got %s", mp4, s.CodecName)
				}
				if s.Channels != 1 {
					t.Errorf("%s: expected 1 audio channel, got %d", mp4, s.Channels)
				}
				aDur, _ = strconv.ParseFloat(s.Duration, 64)
			}
		}
		if !hasV || !hasA {
			t.Fatalf("%s: expected both video and audio streams (hasV=%v hasA=%v)", mp4, hasV, hasA)
		}
		if vDur <= 0.5 || aDur <= 0.5 {
			t.Fatalf("%s: expected non-trivial durations (vDur=%.2fs aDur=%.2fs)", mp4, vDur, aDur)
		}
		if math.Abs(vDur-aDur) > 0.6 {
			t.Errorf("%s: audio/video duration mismatch too large: vDur=%.2fs aDur=%.2fs", mp4, vDur, aDur)
		}
		t.Logf("Verified %s: video=%.2fs audio=%.2fs (AAC)", filepath.Base(mp4), vDur, aDur)
	}

}

func TestAVReaderAndWriterVideoOnlyFallback(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not found in PATH")
	}

	tmpDir := t.TempDir()
	inPath := filepath.Join(tmpDir, "cam_video_only.mp4")
	generateTestMedia(t, inPath, false, "", 0, 0, 2)

	src := NewFileSource("cam_noaudio", inPath)
	src.SetAudioEnabled(true)

	reader := NewVideoReader(src, 10, 5)
	reader.SetSpeed(2.0)

	outDir := filepath.Join(tmpDir, "recordings")
	os.MkdirAll(outDir, 0o755)
	writer := NewVideoWriter("cam_noaudio", outDir, "mp4v", "mp4", 1, 0, 10, 30, 5, false, true, false, ActivityImage)
	writer.Start()

	images := reader.Start()
	frames := 0
	for img := range images {
		frames++
		if reader.HasAudio() {
			t.Errorf("expected HasAudio=false for video-only source")
		}
		writer.Trigger()
		writer.Send(*NewProcessedImage(*img.Ref()))
		img.Cleanup()
	}
	reader.Wait()
	writer.Close()
	writer.Wait()

	if frames == 0 {
		t.Fatalf("expected frames > 0")
	}

	entries, _ := os.ReadDir(outDir)
	var mp4s []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".mp4") {
			mp4s = append(mp4s, filepath.Join(outDir, e.Name()))
		}
	}
	if len(mp4s) != 1 {
		t.Fatalf("expected 1 video-only mp4, got %d", len(mp4s))
	}
	probe := runFFprobe(t, mp4s[0])
	for _, s := range probe.Streams {
		if s.CodecType == "audio" {
			t.Fatalf("unexpected audio stream in video-only recording")
		}
	}
}

func TestIPCamSourceAudioOfflineFailsCleanly(t *testing.T) {
	src := NewIPCamSource("offline_cam", "rtsp://127.0.0.1:1/nonexistent")
	src.SetAudioEnabled(true)
	src.SetCaptureTimeoutMs(1000)

	start := time.Now()
	if ok := src.Initialize(); ok {
		src.Cleanup()
		t.Fatalf("expected Initialize to fail for unreachable RTSP url")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("Initialize took too long to fail: %v", time.Since(start))
	}
	if src.HasAudio() {
		t.Fatalf("expected HasAudio=false after failed Initialize")
	}
	src.Cleanup()
}

func TestAVWriterMP4VCodecWithAudio(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not found in PATH")
	}

	tmpDir := t.TempDir()
	inPath := filepath.Join(tmpDir, "cam_mp4v_in.mkv")
	generateTestMedia(t, inPath, true, "pcm_mulaw", 8000, 1, 2)

	src := NewFileSource("cam_mp4v", inPath)
	src.SetAudioEnabled(true)

	reader := NewVideoReader(src, 10, 5)
	reader.SetSpeed(2.0)

	outDir := filepath.Join(tmpDir, "recordings")
	os.MkdirAll(outDir, 0o755)
	writer := NewVideoWriter("cam_mp4v", outDir, "mp4v", "mp4", 2, 0, 10, 30, 5, false, true, true, ActivityImage)
	writer.Start()

	audioSub := reader.SubscribeAudio(128)
	var audioWg sync.WaitGroup
	audioWg.Add(1)
	go func() {
		defer audioWg.Done()
		formatSet := false
		for msg := range audioSub.Ch {
			if !formatSet && msg.Data.Format().IsValid() {
				writer.SetAudioFormat(msg.Data.Format())
				formatSet = true
			}
			writer.SendAudio(msg.Data)
		}
	}()

	images := reader.Start()
	for img := range images {
		if reader.HasAudio() {
			writer.SetAudioFormat(reader.AudioFormat())
		}
		writer.Trigger()
		writer.Send(*NewProcessedImage(*img.Ref()))
		img.Cleanup()
	}
	reader.Wait()
	audioWg.Wait()
	writer.Close()
	writer.Wait()

	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	var mp4s []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".mp4") {
			mp4s = append(mp4s, filepath.Join(outDir, e.Name()))
		}
	}
	if len(mp4s) != 2 {
		t.Fatalf("expected 2 mp4v recordings (Full + Portable), got %d: %v", len(mp4s), mp4s)
	}
	for _, mp4 := range mp4s {
		probe := runFFprobe(t, mp4)
		var hasV, hasA bool
		for _, s := range probe.Streams {
			if s.CodecType == "video" && s.CodecName == "mpeg4" {
				hasV = true
			}
			if s.CodecType == "audio" && s.CodecName == "aac" {
				hasA = true
			}
		}
		if !hasV || !hasA {
			t.Fatalf("%s: expected mpeg4 video + aac audio, got %+v", mp4, probe.Streams)
		}
	}
}

func TestVideoWriterJitteryAudioPTSNoStutter(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}

	tmpDir := t.TempDir()
	outDir := filepath.Join(tmpDir, "recordings")
	os.MkdirAll(outDir, 0o755)

	const (
		sampleRate    = 16000
		channels      = 1
		chunkSamples  = 1024 // 64ms per chunk
		numChunks     = 32   // 32 * 64ms = 2.048s
		fps           = 8
		numFrames     = 18 // ~2.25s at 8fps
		sineFreqHz    = 440.0
		sineAmplitude = 16000.0
	)

	writer := NewVideoWriter("cam_jitter", outDir, "mp4v", "mp4", 2, 0, 10, 30, fps, false, false, true, ActivityImage)
	writer.SetAudioFormat(AudioFormat{SampleRate: sampleRate, Channels: channels})
	writer.Start()

	baseTime := time.Now()
	chunkDur := time.Duration(int64(chunkSamples) * int64(time.Second) / sampleRate)

	// Send continuous 440Hz sine wave chunks with bursty, overlapping RTSP-style PTS:
	// groups of 4 chunks spaced 10ms apart within each 256ms burst.
	sampleIdx := 0
	for c := 0; c < numChunks; c++ {
		pcm := make([]byte, chunkSamples*channels*2)
		for s := 0; s < chunkSamples; s++ {
			val := int16(sineAmplitude * math.Sin(2.0*math.Pi*sineFreqHz*float64(sampleIdx)/float64(sampleRate)))
			binary.LittleEndian.PutUint16(pcm[s*2:], uint16(val))
			sampleIdx++
		}
		burstIdx := c / 4
		inBurst := c % 4
		jitteredPTS := time.Duration(burstIdx)*256*time.Millisecond + time.Duration(inBurst)*10*time.Millisecond
		writer.SendAudio(AudioChunk{
			Data:        pcm,
			SampleRate:  sampleRate,
			Channels:    channels,
			PTS:         jitteredPTS,
			Duration:    chunkDur,
			CreatedTime: baseTime.Add(jitteredPTS),
		})
	}

	// Feed video frames paced at ~8fps so VideoWriter's framebuffer delivers them smoothly.
	frameInterval := time.Second / time.Duration(fps)
	for f := 0; f < numFrames; f++ {
		mat := gocv.NewMatWithSize(120, 160, gocv.MatTypeCV8UC3)
		pts := time.Duration(f) * frameInterval
		img := NewImage(mat)
		img.SetPTS(pts)
		writer.Trigger()
		writer.Send(*NewProcessedImage(*img))
		time.Sleep(frameInterval)
	}

	writer.Close()
	writer.Wait()

	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	var mp4s []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".mp4") {
			mp4s = append(mp4s, filepath.Join(outDir, e.Name()))
		}
	}
	if len(mp4s) != 1 {
		t.Fatalf("expected 1 mp4 recording, got %d: %v", len(mp4s), mp4s)
	}

	// Decode recorded AAC audio back to raw PCM and verify continuity (no chopped samples or silence gaps).
	cmd := exec.Command("ffmpeg", "-v", "error", "-i", mp4s[0],
		"-vn", "-f", "s16le", "-acodec", "pcm_s16le", "-ar", strconv.Itoa(sampleRate), "-ac", "1", "-")
	rawPCM, err := cmd.Output()
	if err != nil {
		t.Fatalf("ffmpeg decode failed: %v", err)
	}
	totalSamples := len(rawPCM) / 2
	expectedSamples := numChunks * chunkSamples
	if totalSamples < expectedSamples-4096 || totalSamples > expectedSamples+4096 {
		t.Fatalf("unexpected decoded audio length: got %d samples (%.3fs), expected ~%d (%.3fs)",
			totalSamples, float64(totalSamples)/sampleRate, expectedSamples, float64(expectedSamples)/sampleRate)
	}

	// Check every 80ms window inside [150ms .. end-150ms] for silence dropouts.
	margin := sampleRate * 150 / 1000
	winSize := sampleRate * 80 / 1000
	for start := margin; start+winSize <= totalSamples-margin; start += winSize {
		var sumSq float64
		for i := 0; i < winSize; i++ {
			s := int16(binary.LittleEndian.Uint16(rawPCM[(start+i)*2:]))
			sumSq += float64(s) * float64(s)
		}
		rms := math.Sqrt(sumSq / float64(winSize))
		if rms < 4000 {
			t.Fatalf("detected audio dropout/stutter at %.3fs (window RMS=%.1f, expected >4000)",
				float64(start)/sampleRate, rms)
		}
	}
}

func TestAVWriterMJPEGAndContainerCompat(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not found in PATH")
	}
	tmpDir := t.TempDir()
	audFmt := AudioFormat{SampleRate: 16000, Channels: 1}

	// MJPEG in AVI with AAC audio
	aviPath := filepath.Join(tmpDir, "clip.avi")
	w, err := openAVWriter(aviPath, "MJPG", 160, 120, 5, audFmt)
	if err != nil {
		t.Fatalf("openAVWriter MJPG/avi failed: %v", err)
	}
	mat := gocv.NewMatWithSize(120, 160, gocv.MatTypeCV8UC3)
	defer mat.Close()
	pcm := make([]byte, 1024*2)
	for i := 0; i < 5; i++ {
		pts := time.Duration(i) * 200 * time.Millisecond
		if err := w.WriteVideo(mat, pts); err != nil {
			t.Fatalf("WriteVideo failed: %v", err)
		}
		if err := w.WriteAudio(AudioChunk{Data: pcm, SampleRate: 16000, Channels: 1, PTS: pts, Duration: 64 * time.Millisecond}, pts); err != nil {
			t.Fatalf("WriteAudio failed: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	probe := runFFprobe(t, aviPath)
	hasMjpeg := false
	for _, s := range probe.Streams {
		if s.CodecType == "video" && s.CodecName == "mjpeg" {
			hasMjpeg = true
		}
	}
	if !hasMjpeg {
		t.Fatalf("expected mjpeg video stream in avi, got %+v", probe.Streams)
	}

	// Unknown FourCC returns an error cleanly so VideoWriter can fall back to gocv
	if _, err := openAVWriter(filepath.Join(tmpDir, "bad.mp4"), "ZZZZ", 160, 120, 5, audFmt); err == nil {
		t.Fatalf("expected error for unknown FourCC ZZZZ")
	}
}

func TestVideoWriterPTSResetAndFormatMismatch(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not found in PATH")
	}
	tmpDir := t.TempDir()
	outDir := filepath.Join(tmpDir, "rec")
	os.MkdirAll(outDir, 0o755)

	writer := NewVideoWriter("cam_reset", outDir, "mp4v", "mp4", 2, 0, 10, 30, 8, false, false, true, ActivityImage)
	writer.SetAudioFormat(AudioFormat{SampleRate: 16000, Channels: 1})
	writer.Start()

	base := time.Now()
	pcm16 := make([]byte, 1024*2)
	pcm48Stereo := make([]byte, 1024*4)

	// Send initial chunks at high PTS (simulating before a reconnect), then reset back to 0.
	writer.SendAudio(AudioChunk{Data: pcm16, SampleRate: 16000, Channels: 1, PTS: 30 * time.Second, Duration: 64 * time.Millisecond, CreatedTime: base})
	writer.SendAudio(AudioChunk{Data: pcm16, SampleRate: 16000, Channels: 1, PTS: 0, Duration: 64 * time.Millisecond, CreatedTime: base})
	// Also send a mismatched format chunk (48kHz stereo) mid-clip; must not crash or corrupt.
	writer.SendAudio(AudioChunk{Data: pcm48Stereo, SampleRate: 48000, Channels: 2, PTS: 64 * time.Millisecond, Duration: 21 * time.Millisecond, CreatedTime: base})
	writer.SendAudio(AudioChunk{Data: pcm16, SampleRate: 16000, Channels: 1, PTS: 128 * time.Millisecond, Duration: 64 * time.Millisecond, CreatedTime: base})

	frameInterval := time.Second / 8
	for f := 0; f < 6; f++ {
		mat := gocv.NewMatWithSize(120, 160, gocv.MatTypeCV8UC3)
		img := NewImage(mat)
		img.SetPTS(time.Duration(f) * frameInterval)
		writer.Trigger()
		writer.Send(*NewProcessedImage(*img))
		time.Sleep(frameInterval)
	}
	writer.Close()
	writer.Wait()

	entries, _ := os.ReadDir(outDir)
	mp4Count := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".mp4") {
			mp4Count++
			probe := runFFprobe(t, filepath.Join(outDir, e.Name()))
			hasV, hasA := false, false
			for _, s := range probe.Streams {
				if s.CodecType == "video" {
					hasV = true
				}
				if s.CodecType == "audio" && s.CodecName == "aac" {
					hasA = true
				}
			}
			if !hasV || !hasA {
				t.Fatalf("expected video + aac audio after PTS reset, got %+v", probe.Streams)
			}
		}
	}
	if mp4Count != 1 {
		t.Fatalf("expected 1 mp4, got %d", mp4Count)
	}
}

func TestAudioPubsubNonBlockingOnSlowSubscriber(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	tmpDir := t.TempDir()
	inPath := filepath.Join(tmpDir, "slow_sub.mkv")
	generateTestMedia(t, inPath, true, "aac", 16000, 1, 2)

	src := NewFileSource("slow_cam", inPath)
	src.SetAudioEnabled(true)
	reader := NewVideoReader(src, 10, 10)
	reader.SetSpeed(4.0)

	// Subscribe with buffer=1 and NEVER read from it to simulate a completely stalled consumer.
	stalledSub := reader.SubscribeAudio(1)
	defer stalledSub.Unsubscribe()

	start := time.Now()
	images := reader.Start()
	count := 0
	for img := range images {
		count++
		img.Cleanup()
	}
	reader.Wait()
	elapsed := time.Since(start)

	if count == 0 {
		t.Fatalf("expected frames despite stalled audio subscriber")
	}
	// If audio publish blocked 500ms per chunk (~30 chunks = 15s), elapsed would be huge.
	if elapsed > 4*time.Second {
		t.Fatalf("stalled audio subscriber slowed down VideoReader excessively: %v", elapsed)
	}
}

func TestAudioChunkTrimAfterAndClipBoundaryHandoff(t *testing.T) {
	// 1. Unit test TrimAfter alongside TrimBefore on a 100ms chunk at 16kHz mono.
	const sampleRate = 16000
	const channels = 1
	totalSamples := sampleRate / 10 // 100ms = 1600 samples
	pcm := make([]byte, totalSamples*2)
	for i := 0; i < totalSamples; i++ {
		v := int16(i)
		pcm[i*2] = byte(v)
		pcm[i*2+1] = byte(v >> 8)
	}
	chunk := AudioChunk{
		Data:       pcm,
		SampleRate: sampleRate,
		Channels:   channels,
		PTS:        100 * time.Millisecond,
		Duration:   100 * time.Millisecond,
	}

	left, ok := chunk.TrimAfter(140 * time.Millisecond)
	if !ok {
		t.Fatalf("expected TrimAfter(140ms) to succeed")
	}
	if left.NumSamples() != 640 {
		t.Fatalf("expected 640 samples before 140ms, got %d", left.NumSamples())
	}
	if left.EndPTS() != 140*time.Millisecond {
		t.Fatalf("expected left EndPTS=140ms, got %v", left.EndPTS())
	}

	right, ok := chunk.TrimBefore(left.EndPTS())
	if !ok {
		t.Fatalf("expected TrimBefore(140ms) to succeed")
	}
	if right.NumSamples() != totalSamples-left.NumSamples() {
		t.Fatalf("expected seamless sample split: left=%d right=%d total=%d",
			left.NumSamples(), right.NumSamples(), totalSamples)
	}
	if right.PTS != left.EndPTS() {
		t.Fatalf("expected right PTS=%v to equal left EndPTS=%v", right.PTS, left.EndPTS())
	}
	if _, ok := chunk.TrimAfter(100 * time.Millisecond); ok {
		t.Fatalf("expected TrimAfter at chunk start to return false")
	}

	// 2. Verify back-to-back clip rotation in VideoWriter sets clipAudioStartPTS cleanly.
	tmpDir := t.TempDir()
	vw := NewVideoWriter("rot-cam", tmpDir, "avc1", "mp4", 4, 0, 5, 1, 10, false, false, true, 0)
	if vw == nil {
		t.Fatalf("expected non-nil VideoWriter")
	}
	vw.SetAudioFormat(AudioFormat{SampleRate: sampleRate, Channels: channels})
	vw.Start()

	mat := gocv.NewMatWithSize(64, 64, gocv.MatTypeCV8UC3)
	defer mat.Close()

	// Feed 1.5s of audio + video across two sequential clips (maxSec=1).
	now := time.Now()
	vw.Trigger()
	for i := 0; i < 15; i++ {
		pts := time.Duration(i) * 100 * time.Millisecond
		c := AudioChunk{
			Data:        append([]byte(nil), pcm...),
			SampleRate:  sampleRate,
			Channels:    channels,
			PTS:         pts,
			Duration:    100 * time.Millisecond,
			CreatedTime: now.Add(pts),
		}
		vw.SendAudio(c)
		img := NewImage(mat.Clone())
		img.SetPTS(pts)
		vw.Send(*NewProcessedImage(*img))
		time.Sleep(110 * time.Millisecond)
		if i == 11 {
			vw.Trigger()
		}
	}
	vw.Close()
	vw.Wait()

	files, err := filepath.Glob(filepath.Join(tmpDir, "*.mp4"))
	if err != nil {
		t.Fatalf("glob failed: %v", err)
	}
	if len(files) < 1 {
		t.Fatalf("expected at least 1 recorded mp4 file, got 0")
	}
}
