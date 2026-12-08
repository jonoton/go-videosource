package videosource

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"gocv.io/x/gocv"
)

func generateHighFPSMedia(t *testing.T, outPath string, width, height, fps, gop, durationSec int, withAudio bool) {
	t.Helper()
	args := []string{
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=duration=" + strconv.Itoa(durationSec) + ":size=" + strconv.Itoa(width) + "x" + strconv.Itoa(height) + ":rate=" + strconv.Itoa(fps),
	}
	if withAudio {
		args = append(args,
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration="+strconv.Itoa(durationSec),
			"-c:v", "libx264", "-pix_fmt", "yuv420p", "-g", strconv.Itoa(gop), "-keyint_min", strconv.Itoa(gop), "-sc_threshold", "0",
			"-c:a", "aac", "-ac", "1", "-ar", "48000",
		)
	} else {
		args = append(args,
			"-c:v", "libx264", "-pix_fmt", "yuv420p", "-g", strconv.Itoa(gop), "-keyint_min", strconv.Itoa(gop), "-sc_threshold", "0",
			"-an",
		)
	}
	args = append(args, outPath)
	cmd := exec.Command("ffmpeg", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generateHighFPSMedia failed: %v\n%s", err, string(out))
	}
}

func countVideoFrames(t *testing.T, mediaPath string) int {
	t.Helper()
	cmd := exec.Command("ffprobe", "-v", "error", "-count_packets", "-select_streams", "v:0",
		"-show_entries", "stream=nb_read_packets", "-of", "json", mediaPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe count_packets failed on %s: %v\n%s", mediaPath, err, string(out))
	}
	var res struct {
		Streams []struct {
			NbReadPackets string `json:"nb_read_packets"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("ffprobe json parse failed: %v\n%s", err, string(out))
	}
	if len(res.Streams) == 0 {
		t.Fatalf("no video stream in %s", mediaPath)
	}
	n, err := strconv.Atoi(res.Streams[0].NbReadPackets)
	if err != nil {
		t.Fatalf("invalid nb_read_packets %q: %v", res.Streams[0].NbReadPackets, err)
	}
	return n
}

func TestVideoWriterTriggerNonBlocking(t *testing.T) {
	tmpDir := t.TempDir()
	vw := NewVideoWriter("trig_cam", tmpDir, "avc1", "mp4", 10, 0, 5, 10, 10, false, false, true, 0)
	vw.Start()
	defer func() {
		vw.Close()
		vw.Wait()
	}()

	// Hammer Trigger() rapidly without ever stalling
	start := time.Now()
	for i := 0; i < 200; i++ {
		vw.Trigger()
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("Trigger() blocked unexpectedly: took %v for 200 calls", elapsed)
	}
}

func TestAVWriterHardwareEncodeFallback(t *testing.T) {
	tmpDir := t.TempDir()
	outPath := filepath.Join(tmpDir, "hw_fallback.mp4")

	w, err := openAVWriterEx(outPath, "avc1", 320, 240, 15, AudioFormat{}, true)
	if err != nil {
		t.Fatalf("openAVWriterEx with allowHardwareEncode=true failed: %v", err)
	}
	encName := w.EncoderName()
	if encName == "" {
		t.Fatalf("expected non-empty video encoder name")
	}

	mat := gocv.NewMatWithSize(240, 320, gocv.MatTypeCV8UC3)
	defer mat.Close()
	for i := 0; i < 15; i++ {
		if err := w.WriteVideo(mat, time.Duration(i)*time.Second/15); err != nil {
			_ = w.Close()
			t.Fatalf("WriteVideo %d failed: %v", i, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	probe := runFFprobe(t, outPath)
	if len(probe.Streams) != 1 || probe.Streams[0].CodecType != "video" {
		t.Fatalf("expected 1 video stream, got %+v", probe.Streams)
	}
	if n := countVideoFrames(t, outPath); n != 15 {
		t.Fatalf("expected 15 video frames, got %d", n)
	}
}

func TestPacketPassthroughAndAsyncPortable(t *testing.T) {
	tmpDir := t.TempDir()
	inPath := filepath.Join(tmpDir, "in_30fps.mp4")
	// 3 seconds at 30fps (90 frames), GOP=15 (keyframe every 0.5s), 640x360 + 48kHz mono AAC
	generateHighFPSMedia(t, inPath, 640, 360, 30, 15, 3, true)

	src := NewFileSource("pt_cam", inPath)
	src.SetAudioEnabled(true)
	src.SetPacketPassthroughEnabled(true)
	src.SetMaxDecodeFps(5)

	reader := NewVideoReader(src, 30, 30)
	reader.SetPacketPassthroughEnabled(true)
	reader.SetMaxDecodeFps(5)

	outDir := filepath.Join(tmpDir, "out")
	if err := os.MkdirAll(outDir, 0755); err != nil {
		t.Fatal(err)
	}

	vw := NewVideoWriter("pt_cam", outDir, "avc1", "mp4", 10, 2, 5, 10, 30, true, true, true, 0)
	vw.PortableWidth = 480
	vw.SetPassthrough(true)
	vw.SetAsyncPortable(true)
	vw.Start()

	pktSub := reader.SubscribeVideoPackets(512)
	audioSub := reader.SubscribeAudio(256)
	decodedCh := reader.Start()

	decodedCount := 0
	packetCount := 0
	var lastSharedMat interface{}

	doneDec := make(chan struct{})
	go func() {
		defer close(doneDec)
		for img := range decodedCh {
			if img.SharedMat != lastSharedMat {
				decodedCount++
				lastSharedMat = img.SharedMat
			}
			if p := reader.VideoStreamParams(); p.IsValid() {
				vw.SetVideoStreamParams(p)
			}
			if af := reader.AudioFormat(); af.IsValid() {
				vw.SetAudioFormat(af)
			}
			vw.Send(ProcessedImage{Original: img})
		}
	}()

	doneAudio := make(chan struct{})
	go func() {
		defer close(doneAudio)
		for msg := range audioSub.Ch {
			if af := reader.AudioFormat(); af.IsValid() {
				vw.SetAudioFormat(af)
			}
			vw.SendAudio(msg.Data)
		}
	}()

	paramsSet := false
	for msg := range pktSub.Ch {
		packetCount++
		if !paramsSet {
			if p := reader.VideoStreamParams(); p.IsValid() {
				vw.SetVideoStreamParams(p)
				paramsSet = true
			}
		}
		if af := reader.AudioFormat(); af.IsValid() {
			vw.SetAudioFormat(af)
		}
		if packetCount == 1 {
			vw.Trigger()
		}
		vw.SendVideoPacket(msg.Data)
	}

	<-doneDec
	<-doneAudio
	reader.Wait()
	vw.Close()
	vw.Wait() // waits for async portable transcode to finish

	if packetCount < 85 {
		t.Fatalf("expected ~90 compressed packets, got %d", packetCount)
	}
	// With maxDecodeFps=5 over 3 seconds, decoded frames should be substantially fewer than 90
	if decodedCount >= packetCount {
		t.Fatalf("expected maxDecodeFps=5 to throttle decoded frames (%d) below packet count (%d)", decodedCount, packetCount)
	}

	// Verify outputs: _Full.mp4, _Portable.mp4, and .preview
	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	var fullPath, portablePath, previewPath string
	for _, e := range entries {
		name := e.Name()
		if strings.HasSuffix(name, "_Full.mp4") {
			fullPath = filepath.Join(outDir, name)
		} else if strings.HasSuffix(name, "_Portable.mp4") {
			portablePath = filepath.Join(outDir, name)
		} else if strings.HasSuffix(name, ".preview") {
			previewPath = filepath.Join(outDir, name)
		}
	}
	if fullPath == "" {
		t.Fatalf("expected _Full.mp4 in %v", entries)
	}
	if portablePath == "" {
		t.Fatalf("expected async _Portable.mp4 in %v", entries)
	}
	if previewPath == "" {
		t.Fatalf("expected .preview in %v", entries)
	}

	fullProbe := runFFprobe(t, fullPath)
	hasVideo, hasAudio := false, false
	for _, s := range fullProbe.Streams {
		if s.CodecType == "video" {
			hasVideo = true
			if s.CodecName != "h264" || s.Width != 640 || s.Height != 360 {
				t.Fatalf("unexpected full video stream: %+v", s)
			}
		}
		if s.CodecType == "audio" {
			hasAudio = true
			if s.CodecName != "aac" {
				t.Fatalf("unexpected full audio codec: %+v", s)
			}
		}
	}
	if !hasVideo || !hasAudio {
		t.Fatalf("expected video+audio in %s, got %+v", fullPath, fullProbe.Streams)
	}
	if n := countVideoFrames(t, fullPath); n < 85 {
		t.Fatalf("expected >=85 stream-copied frames in _Full.mp4, got %d", n)
	}

	portProbe := runFFprobe(t, portablePath)
	pVideo, pAudio := false, false
	for _, s := range portProbe.Streams {
		if s.CodecType == "video" {
			pVideo = true
			if s.Width != 480 {
				t.Fatalf("expected portable width 480, got %d", s.Width)
			}
		}
		if s.CodecType == "audio" {
			pAudio = true
			if s.CodecName != "aac" {
				t.Fatalf("expected portable copied AAC audio, got %+v", s)
			}
		}
	}
	if !pVideo || !pAudio {
		t.Fatalf("expected video+audio in portable %s, got %+v", portablePath, portProbe.Streams)
	}
}

func TestPacketPassthroughPortableOnly(t *testing.T) {
	tmpDir := t.TempDir()
	inPath := filepath.Join(tmpDir, "in_po.mp4")
	generateHighFPSMedia(t, inPath, 320, 240, 30, 15, 2, false)

	src := NewFileSource("po_cam", inPath)
	src.SetPacketPassthroughEnabled(true)

	reader := NewVideoReader(src, 30, 30)
	reader.SetPacketPassthroughEnabled(true)

	outDir := filepath.Join(tmpDir, "out")
	if err := os.MkdirAll(outDir, 0755); err != nil {
		t.Fatal(err)
	}

	// savePortable=true, saveFull=false -> portableOnly mode
	vw := NewVideoWriter("po_cam", outDir, "avc1", "mp4", 10, 0, 5, 10, 30, false, true, false, 0)
	vw.SetPassthrough(true)
	vw.Start()

	pktSub := reader.SubscribeVideoPackets(512)
	decodedCh := reader.Start()

	doneDec := make(chan struct{})
	go func() {
		defer close(doneDec)
		for img := range decodedCh {
			img.Cleanup()
		}
	}()

	triggered := false
	for msg := range pktSub.Ch {
		if !triggered {
			if p := reader.VideoStreamParams(); p.IsValid() {
				vw.SetVideoStreamParams(p)
			}
			vw.Trigger()
			triggered = true
		}
		vw.SendVideoPacket(msg.Data)
	}

	<-doneDec
	reader.Wait()
	vw.Close()
	vw.Wait()

	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	var hasFull, hasPortable bool
	var portablePath string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "_Full.mp4") {
			hasFull = true
		}
		if strings.HasSuffix(e.Name(), "_Portable.mp4") {
			hasPortable = true
			portablePath = filepath.Join(outDir, e.Name())
		}
	}
	if hasFull {
		t.Fatalf("did not expect _Full.mp4 when saveFull=false")
	}
	if !hasPortable {
		t.Fatalf("expected direct _Portable.mp4 when savePortable=true, saveFull=false, passthrough=true")
	}
	if n := countVideoFrames(t, portablePath); n < 55 {
		t.Fatalf("expected ~60 stream-copied frames in _Portable.mp4, got %d", n)
	}
}

func TestPacketPassthroughSegmentRotation(t *testing.T) {
	tmpDir := t.TempDir()
	inPath := filepath.Join(tmpDir, "in_rot.mp4")
	// 3 seconds at 30fps, GOP=15 (0.5s), maxSec=1 -> should rotate into >=2 clips on keyframe boundaries
	generateHighFPSMedia(t, inPath, 320, 240, 30, 15, 3, false)

	src := NewFileSource("rot_cam", inPath)
	src.SetPacketPassthroughEnabled(true)

	reader := NewVideoReader(src, 30, 30)
	reader.SetPacketPassthroughEnabled(true)

	outDir := filepath.Join(tmpDir, "out")
	if err := os.MkdirAll(outDir, 0755); err != nil {
		t.Fatal(err)
	}

	vw := NewVideoWriter("rot_cam", outDir, "avc1", "mp4", 10, 0, 5, 1, 30, false, true, false, 0) // maxSec=1
	vw.SetPassthrough(true)
	vw.Start()

	pktSub := reader.SubscribeVideoPackets(512)
	decodedCh := reader.Start()

	doneDec := make(chan struct{})
	go func() {
		defer close(doneDec)
		for img := range decodedCh {
			img.Cleanup()
		}
	}()

	paramsSet := false
	for msg := range pktSub.Ch {
		if !paramsSet {
			if p := reader.VideoStreamParams(); p.IsValid() {
				vw.SetVideoStreamParams(p)
				paramsSet = true
			}
		}
		vw.Trigger()
		vw.SendVideoPacket(msg.Data)
	}

	<-doneDec
	reader.Wait()
	vw.Close()
	vw.Wait()

	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	clips := []string{}
	totalFrames := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "_Portable.mp4") {
			p := filepath.Join(outDir, e.Name())
			clips = append(clips, p)
			totalFrames += countVideoFrames(t, p)
		}
	}
	if len(clips) < 2 {
		t.Fatalf("expected segment rotation into >=2 clips for 3s stream with maxSec=1, got %d (%v)", len(clips), clips)
	}
	if totalFrames < 85 {
		t.Fatalf("expected >=85 total frames across rotated clips, got %d", totalFrames)
	}
}

func TestMaxDecodeFpsCadenceAccuracy(t *testing.T) {
	// Verify maxDecodeFps=4 yields exact 4.00 FPS (12 decoded frames over 3s)
	// across both divisor (8 FPS) and non-divisor (10, 15, 30 FPS) sources while
	// preserving 100% of raw compressed video packets.
	for _, srcFps := range []int{8, 10, 15, 30} {
		t.Run(strconv.Itoa(srcFps)+"fps", func(t *testing.T) {
			tmpDir := t.TempDir()
			inPath := filepath.Join(tmpDir, "in.mp4")
			generateHighFPSMedia(t, inPath, 320, 180, srcFps, srcFps, 3, false)

			reader, err := openAVReaderEx(inPath, "", 3000, false, true, 4)
			if err != nil {
				t.Fatalf("openAVReaderEx failed: %v", err)
			}
			defer reader.Close()

			pktCount := 0
			decCount := 0
			for {
				evType, img, _, _ := reader.ReadEvent()
				switch evType {
				case avEventVideoPacket:
					pktCount++
				case avEventVideo:
					decCount++
					img.Cleanup()
				case avEventEOF, avEventError:
					goto done
				}
			}
		done:
			expectedPkts := srcFps * 3
			if pktCount != expectedPkts {
				t.Fatalf("srcFps=%d: expected %d raw packets, got %d", srcFps, expectedPkts, pktCount)
			}
			// 3 seconds at maxDecodeFps=4 => 12 decoded frames (4.00 FPS, not 3 FPS drift)
			if decCount != 12 {
				t.Fatalf("srcFps=%d: expected 12 decoded frames (4.00 FPS), got %d", srcFps, decCount)
			}
		})
	}
}

func TestAVReaderBackwardPTSJumpDoesNotStallDecode(t *testing.T) {
	tmpDir := t.TempDir()
	seg1 := filepath.Join(tmpDir, "seg1.ts")
	seg2 := filepath.Join(tmpDir, "seg2.ts")
	combined := filepath.Join(tmpDir, "jump.ts")

	// Segment 1: 2s @ 8fps starting at PTS=100s
	cmd1 := exec.Command("ffmpeg", "-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=duration=2:size=320x180:rate=8",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-g", "8", "-keyint_min", "8", "-sc_threshold", "0",
		"-output_ts_offset", "100", "-f", "mpegts", seg1)
	if out, err := cmd1.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg seg1 failed: %v\n%s", err, string(out))
	}
	// Segment 2: 2s @ 8fps jumping BACKWARD to PTS=10s (90s below base_pts_us, simulating RTSP RTCP SR re-base)
	cmd2 := exec.Command("ffmpeg", "-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=duration=2:size=320x180:rate=8",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-g", "8", "-keyint_min", "8", "-sc_threshold", "0",
		"-output_ts_offset", "10", "-f", "mpegts", seg2)
	if out, err := cmd2.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg seg2 failed: %v\n%s", err, string(out))
	}

	b1, err := os.ReadFile(seg1)
	if err != nil {
		t.Fatal(err)
	}
	b2, err := os.ReadFile(seg2)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(combined, append(b1, b2...), 0644); err != nil {
		t.Fatal(err)
	}

	reader, err := openAVReaderEx(combined, "", 3000, false, true, 4)
	if err != nil {
		t.Fatalf("openAVReaderEx failed: %v", err)
	}
	defer reader.Close()

	pktCount := 0
	decCount := 0
	var lastPktDTS time.Duration
	var lastDecPTS time.Duration
	for {
		evType, img, _, pkt := reader.ReadEvent()
		switch evType {
		case avEventVideoPacket:
			if pktCount > 0 && pkt.DTS <= lastPktDTS {
				t.Fatalf("packet %d DTS went non-monotonic: %v <= %v", pktCount, pkt.DTS, lastPktDTS)
			}
			lastPktDTS = pkt.DTS
			pktCount++
		case avEventVideo:
			if decCount > 0 && img.PTS() <= lastDecPTS {
				img.Cleanup()
				t.Fatalf("decoded frame %d PTS went non-monotonic: %v <= %v", decCount, img.PTS(), lastDecPTS)
			}
			lastDecPTS = img.PTS()
			decCount++
			img.Cleanup()
		case avEventEOF, avEventError:
			goto done
		}
	}
done:
	if pktCount < 30 {
		t.Fatalf("expected >=30 raw packets across both segments, got %d", pktCount)
	}
	// 4 seconds total at maxDecodeFps=4 => should decode ~16 frames (8 per segment), NOT stall after the jump!
	if decCount < 14 {
		t.Fatalf("decode stalled after backward PTS jump: expected >=14 decoded frames, got %d (lastPTS=%v)", decCount, lastDecPTS)
	}
	if lastDecPTS < 3*time.Second {
		t.Fatalf("expected continuous monotonic video PTS >=3s across backward jump, got %v", lastDecPTS)
	}
	if lastPktDTS < 3*time.Second {
		t.Fatalf("expected continuous monotonic packet DTS >=3s across backward jump, got %v", lastPktDTS)
	}
}

func TestAVReadWaitTimeout(t *testing.T) {
	cases := []struct {
		maxDecodeFps int
		want         time.Duration
	}{
		{0, 250 * time.Millisecond},
		{10, 350 * time.Millisecond},
		{4, 500 * time.Millisecond},
		{2, 750 * time.Millisecond},
		{1, 1250 * time.Millisecond},
	}
	for _, tc := range cases {
		if got := avReadWaitTimeout(tc.maxDecodeFps); got != tc.want {
			t.Fatalf("avReadWaitTimeout(%d) = %v, want %v", tc.maxDecodeFps, got, tc.want)
		}
	}
}

func TestPacketPassthroughLateTriggerAtEOF(t *testing.T) {
	tmpDir := t.TempDir()
	inPath := filepath.Join(tmpDir, "replay_single_gop.mp4")
	// 2s @ 10fps with single keyframe at frame 0 (GOP=60)
	generateHighFPSMedia(t, inPath, 320, 180, 10, 60, 2, false)

	reader, err := openAVReaderEx(inPath, "", 3000, false, true, 0)
	if err != nil {
		t.Fatalf("openAVReaderEx failed: %v", err)
	}
	params := reader.VideoStreamParams()
	var pkts []VideoPacket
	for {
		evType, img, _, pkt := reader.ReadEvent()
		switch evType {
		case avEventVideoPacket:
			pkts = append(pkts, pkt)
		case avEventVideo:
			img.Cleanup()
		case avEventEOF, avEventError:
			goto collected
		}
	}
collected:
	reader.Close()
	if len(pkts) != 20 {
		t.Fatalf("expected 20 packets, got %d", len(pkts))
	}

	outDir := filepath.Join(tmpDir, "recordings")
	if err := os.MkdirAll(outDir, 0755); err != nil {
		t.Fatal(err)
	}
	vw := NewVideoWriter("replay_cam", outDir, "mp4v", "mp4", 0, 4, 10, 60, 10, false, true, false, ActivityObject)
	vw.SetPassthrough(true)
	vw.SetVideoStreamParams(params)
	vw.Start()

	// Feed ALL packets before Trigger (simulating async detection finishing right at replay EOF)
	for _, pkt := range pkts {
		vw.SendVideoPacket(pkt)
	}
	time.Sleep(50 * time.Millisecond)
	vw.Trigger()
	vw.Close()
	vw.Wait()

	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	var mp4s []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "_Portable.mp4") {
			mp4s = append(mp4s, filepath.Join(outDir, e.Name()))
		}
	}
	if len(mp4s) != 1 {
		t.Fatalf("expected 1 passthrough event clip on late Trigger at EOF, got %d (%v)", len(mp4s), mp4s)
	}
	if n := countVideoFrames(t, mp4s[0]); n != 20 {
		t.Fatalf("expected 20 frames in saved event clip, got %d", n)
	}
}

func TestPacketPassthroughLongGOPZeroPreSec(t *testing.T) {
	tmpDir := t.TempDir()
	inPath := filepath.Join(tmpDir, "long_gop.mp4")
	// 5s @ 8fps with a single keyframe at t=0 (GOP=100, >3s old when triggered at t=4s)
	generateHighFPSMedia(t, inPath, 320, 180, 8, 100, 5, false)

	reader, err := openAVReaderEx(inPath, "", 3000, false, true, 0)
	if err != nil {
		t.Fatalf("openAVReaderEx failed: %v", err)
	}
	params := reader.VideoStreamParams()
	var pkts []VideoPacket
	for {
		evType, img, _, pkt := reader.ReadEvent()
		switch evType {
		case avEventVideoPacket:
			pkts = append(pkts, pkt)
		case avEventVideo:
			img.Cleanup()
		case avEventEOF, avEventError:
			goto collected
		}
	}
collected:
	reader.Close()

	outDir := filepath.Join(tmpDir, "recordings")
	if err := os.MkdirAll(outDir, 0755); err != nil {
		t.Fatal(err)
	}
	vw := NewVideoWriter("longgop_cam", outDir, "mp4v", "mp4", 0, 0, 10, 60, 8, false, true, false, ActivityObject)
	vw.SetPassthrough(true)
	vw.SetVideoStreamParams(params)
	vw.Start()

	for idx, pkt := range pkts {
		vw.SendVideoPacket(pkt)
		if idx == 32 { // ~4s into a 5s GOP (keyframe is 4s old > previous 3s cutoff)
			vw.Trigger()
		}
	}
	vw.Close()
	vw.Wait()

	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	var mp4s []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "_Portable.mp4") {
			mp4s = append(mp4s, filepath.Join(outDir, e.Name()))
		}
	}
	if len(mp4s) != 1 {
		t.Fatalf("expected 1 clip for long-GOP stream with maxPreSec=0, got %d (%v)", len(mp4s), mp4s)
	}
	if n := countVideoFrames(t, mp4s[0]); n < 35 {
		t.Fatalf("expected >=35 frames in saved clip, got %d", n)
	}
}

func TestPacketPassthroughHugeGOPFallbackToEncode(t *testing.T) {
	tmpDir := t.TempDir()
	outDir := filepath.Join(tmpDir, "recordings")
	if err := os.MkdirAll(outDir, 0755); err != nil {
		t.Fatal(err)
	}
	// Construct a VideoWriter with maxPreSec=4 (cap = 2 * maxPkts = 2400 packets).
	vw := NewVideoWriter("hugegop_cam", outDir, "mp4v", "mp4", 0, 4, 10, 60, 8, true, true, true, ActivityObject)
	vw.SetPassthrough(true)
	vw.SetVideoStreamParams(VideoStreamParams{
		CodecID:   27, // H264
		CodecName: "h264",
		Width:     320,
		Height:    180,
		FPSNum:    30,
		FPSDen:    1,
	})
	vw.Start()

	// Feed 1 keyframe followed by 2500 non-keyframe packets (>2400 cap) to trigger keyframe-loss fallback.
	for i := 0; i < 2500; i++ {
		for len(vw.packetCh) > 256 {
			time.Sleep(time.Millisecond)
		}
		vw.SendVideoPacket(VideoPacket{
			Data:        []byte{0x00, 0x00, 0x00, 0x01, 0x65},
			PTS:         time.Duration(i) * (time.Second / 30),
			DTS:         time.Duration(i) * (time.Second / 30),
			Duration:    time.Second / 30,
			IsKeyframe:  i == 0,
			CreatedTime: time.Now(),
		})
	}
	// Wait briefly for packet goroutine to hit the cap and switch passthroughFallback=true.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && vw.shouldUsePassthrough() {
		time.Sleep(10 * time.Millisecond)
	}
	if vw.shouldUsePassthrough() {
		vw.Close()
		vw.Wait()
		t.Fatalf("expected VideoWriter to fall back from passthrough after >2400 packets without a new keyframe")
	}

	// Send decoded frames while in fallback mode and trigger near the end.
	for i := 0; i < 8; i++ {
		mat := gocv.NewMatWithSize(180, 320, gocv.MatTypeCV8UC3)
		img := NewImage(mat)
		img.SetPTS(time.Duration(i) * (time.Second / 8))
		vw.Send(*NewProcessedImage(*img))
		time.Sleep(25 * time.Millisecond)
	}
	vw.Trigger()
	time.Sleep(150 * time.Millisecond)
	vw.Close()
	vw.Wait()

	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	var portables []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "_Portable.mp4") {
			portables = append(portables, filepath.Join(outDir, e.Name()))
		}
	}
	if len(portables) != 1 {
		t.Fatalf("expected 1 fallback-encoded _Portable.mp4 clip after huge GOP overflow, got %d (%v)", len(portables), entries)
	}
}

func assertFFmpegDecodesCleanly(t *testing.T, mediaPath string) {
	t.Helper()
	cmd := exec.Command("ffmpeg", "-v", "error", "-i", mediaPath, "-f", "null", "-")
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "" {
		t.Fatalf("ffmpeg decode reported errors on %s: err=%v output=%q", mediaPath, err, string(out))
	}
}

func TestPacketPassthroughDroppedPacketResyncAtKeyframe(t *testing.T) {
	tmpDir := t.TempDir()
	inPath := filepath.Join(tmpDir, "in_drop.mp4")
	// 3s at 30fps, GOP=15 (6 keyframes -> 90 packets)
	generateHighFPSMedia(t, inPath, 320, 240, 30, 15, 3, false)

	r, err := openAVReaderEx(inPath, "", 5000, false, true, 0)
	if err != nil {
		t.Fatalf("openAVReaderEx failed: %v", err)
	}
	params := r.VideoStreamParams()
	var pkts []VideoPacket
	for {
		evType, img, _, pkt := r.ReadEvent()
		if evType == avEventVideo {
			img.Cleanup()
		} else if evType == avEventVideoPacket {
			pkts = append(pkts, pkt)
		} else if evType == avEventEOF || evType == avEventError {
			break
		}
	}
	r.Close()
	if len(pkts) < 60 {
		t.Fatalf("expected >=60 packets, got %d", len(pkts))
	}
	for i := 1; i < len(pkts); i++ {
		if pkts[i].Seq != pkts[i-1].Seq+1 {
			t.Fatalf("expected contiguous Seq, got %d after %d", pkts[i].Seq, pkts[i-1].Seq)
		}
	}

	outDir := filepath.Join(tmpDir, "out")
	if err := os.MkdirAll(outDir, 0755); err != nil {
		t.Fatal(err)
	}
	vw := NewVideoWriter("drop_cam", outDir, "avc1", "mp4", 10, 0, 10, 30, 30, false, true, false, 0)
	vw.SetPassthrough(true)
	vw.SetVideoStreamParams(params)
	vw.Start()

	vw.Trigger()
	// Find 2nd and 3rd keyframe indices so we can drop packets in the middle of GOP 1.
	var kfIdx []int
	for i, pkt := range pkts {
		if pkt.IsKeyframe {
			kfIdx = append(kfIdx, i)
		}
	}
	if len(kfIdx) < 4 {
		t.Fatalf("expected >=4 keyframes, got %d", len(kfIdx))
	}
	dropStart := kfIdx[1] + 2
	dropEnd := kfIdx[1] + 5 // drop 3 P-frames mid-GOP
	for i, pkt := range pkts {
		if i >= dropStart && i < dropEnd {
			continue
		}
		vw.SendVideoPacket(pkt)
		time.Sleep(2 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	vw.Close()
	vw.Wait()

	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	var clips []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "_Portable.mp4") {
			clips = append(clips, filepath.Join(outDir, e.Name()))
		}
	}
	if len(clips) != 2 {
		t.Fatalf("expected 2 clean clips split around dropped-packet gap, got %d (%v)", len(clips), entries)
	}
	totalFrames := 0
	for _, c := range clips {
		assertFFmpegDecodesCleanly(t, c)
		n := countVideoFrames(t, c)
		if n == 0 {
			t.Fatalf("expected >0 frames in %s", c)
		}
		totalFrames += n
	}
	// Pre-gap clip has GOP 0 + 2 frames of GOP 1; rest of GOP 1 after the gap must be discarded until kfIdx[2].
	expected := dropStart + (len(pkts) - kfIdx[2])
	if totalFrames != expected {
		t.Fatalf("expected %d clean frames (excluding orphan post-gap P-frames), got %d", expected, totalFrames)
	}
}

func TestPacketPassthroughBFramesAndAudioSync(t *testing.T) {
	tmpDir := t.TempDir()
	inPath := filepath.Join(tmpDir, "bframes_av.mp4")
	// H.264 with 2 consecutive B-frames (-bf 2) + AAC audio (negative initial DTS in MP4).
	cmd := exec.Command("ffmpeg", "-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=duration=2:size=320x240:rate=30",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=2",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-bf", "2", "-g", "15", "-keyint_min", "15", "-sc_threshold", "0",
		"-c:a", "aac", "-ac", "1", "-ar", "48000",
		inPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate B-frame media failed: %v\n%s", err, string(out))
	}

	r, err := openAVReaderEx(inPath, "", 5000, true, true, 0)
	if err != nil {
		t.Fatalf("openAVReaderEx failed: %v", err)
	}
	params := r.VideoStreamParams()
	audFmt := r.AudioFormat()
	var pkts []VideoPacket
	var chunks []AudioChunk
	var firstVidPTS, firstAudPTS time.Duration
	hasVid, hasAud := false, false
	outOfOrderPTS := 0
	for {
		evType, img, chunk, pkt := r.ReadEvent()
		switch evType {
		case avEventVideo:
			if !hasVid {
				firstVidPTS = img.PTS()
				hasVid = true
			}
			img.Cleanup()
		case avEventVideoPacket:
			if len(pkts) > 0 {
				if pkt.DTS <= pkts[len(pkts)-1].DTS {
					t.Fatalf("non-monotonic DTS: %v after %v", pkt.DTS, pkts[len(pkts)-1].DTS)
				}
				if pkt.PTS < pkts[len(pkts)-1].PTS {
					outOfOrderPTS++
				}
			}
			if pkt.PTS < pkt.DTS {
				t.Fatalf("PTS %v < DTS %v", pkt.PTS, pkt.DTS)
			}
			pkts = append(pkts, pkt)
		case avEventAudio:
			if !hasAud {
				firstAudPTS = chunk.PTS
				hasAud = true
			}
			chunks = append(chunks, chunk)
		case avEventEOF, avEventError:
			goto doneRead
		}
	}
doneRead:
	r.Close()

	if outOfOrderPTS == 0 {
		t.Fatalf("expected B-frame out-of-order packet PTS, got 0 across %d packets", len(pkts))
	}
	// Startup A/V offset must stay tightly aligned (not permanently shifted by negative initial DTS).
	if hasVid && hasAud {
		diff := firstVidPTS - firstAudPTS
		if diff < 0 {
			diff = -diff
		}
		if diff > 100*time.Millisecond {
			t.Fatalf("startup A/V PTS offset too large: video=%v audio=%v (diff=%v)", firstVidPTS, firstAudPTS, diff)
		}
	}
	if len(pkts) > 10 {
		// Verify later packets aren't shifted ahead of audio by the initial B-frame DTS offset.
		lastPktPTS := pkts[len(pkts)-1].PTS
		lastAudEnd := chunks[len(chunks)-1].EndPTS()
		diff := lastPktPTS - lastAudEnd
		if diff < 0 {
			diff = -diff
		}
		if diff > 150*time.Millisecond {
			t.Fatalf("end A/V PTS drift too large: lastPkt=%v lastAudEnd=%v", lastPktPTS, lastAudEnd)
		}
	}

	// Remux via VideoWriter with low outFps=4 to verify closeRecord uses stream FPS (30) not outFps (4).
	outDir := filepath.Join(tmpDir, "out")
	if err := os.MkdirAll(outDir, 0755); err != nil {
		t.Fatal(err)
	}
	vw := NewVideoWriter("bframe_cam", outDir, "avc1", "mp4", 10, 0, 10, 30, 4, false, true, false, 0)
	vw.SetPassthrough(true)
	vw.SetVideoStreamParams(params)
	vw.SetAudioFormat(audFmt)
	vw.Start()
	vw.Trigger()
	for _, c := range chunks {
		vw.SendAudio(c)
	}
	for _, pkt := range pkts {
		vw.SendVideoPacket(pkt)
	}
	time.Sleep(100 * time.Millisecond)
	vw.Close()
	vw.Wait()

	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	var outFile string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "_Portable.mp4") {
			outFile = filepath.Join(outDir, e.Name())
		}
	}
	if outFile == "" {
		t.Fatalf("expected _Portable.mp4 in %v", entries)
	}
	assertFFmpegDecodesCleanly(t, outFile)
	if n := countVideoFrames(t, outFile); n != len(pkts) {
		t.Fatalf("expected %d remuxed frames, got %d", len(pkts), n)
	}
}

func TestAVReaderMissingDTSBFramesDisplayOrder(t *testing.T) {
	tmpDir := t.TempDir()
	inPath := filepath.Join(tmpDir, "bframes_nodts.mkv")
	// Matroska stores PTS only (no DTS in SimpleBlocks), exercising the !has_raw_dts && has_raw_pts path.
	cmd := exec.Command("ffmpeg", "-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=duration=1:size=320x240:rate=30",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-bf", "2", "-g", "15", "-keyint_min", "15", "-sc_threshold", "0",
		"-an", inPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate MKV B-frame media failed: %v\n%s", err, string(out))
	}

	r, err := openAVReaderEx(inPath, "", 5000, false, true, 0)
	if err != nil {
		t.Fatalf("openAVReaderEx failed: %v", err)
	}
	var pkts []VideoPacket
	outOfOrderPTS := 0
	for {
		evType, img, _, pkt := r.ReadEvent()
		if evType == avEventVideo {
			img.Cleanup()
		} else if evType == avEventVideoPacket {
			if len(pkts) > 0 {
				if pkt.DTS <= pkts[len(pkts)-1].DTS {
					t.Fatalf("non-monotonic synthesized DTS: %v after %v", pkt.DTS, pkts[len(pkts)-1].DTS)
				}
				if pkt.PTS < pkts[len(pkts)-1].PTS {
					outOfOrderPTS++
				}
			}
			if pkt.PTS < pkt.DTS {
				t.Fatalf("PTS %v < DTS %v at pkt %d", pkt.PTS, pkt.DTS, len(pkts))
			}
			pkts = append(pkts, pkt)
		} else if evType == avEventEOF || evType == avEventError {
			break
		}
	}
	r.Close()
	if len(pkts) < 25 {
		t.Fatalf("expected >=25 packets from MKV, got %d", len(pkts))
	}
	if outOfOrderPTS == 0 {
		t.Fatalf("expected preserved B-frame PTS reordering when DTS is omitted, got 0 out-of-order PTS")
	}
}

func TestAVWriterHEVCPassthroughHVC1Tag(t *testing.T) {
	tmpDir := t.TempDir()
	inPath := filepath.Join(tmpDir, "in_hevc.mp4")
	cmd := exec.Command("ffmpeg", "-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=duration=1:size=320x240:rate=15",
		"-c:v", "libx265", "-pix_fmt", "yuv420p", "-x265-params", "log-level=error:keyint=15",
		"-an", inPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("libx265 not available in ffmpeg: %v (%s)", err, string(out))
	}

	r, err := openAVReaderEx(inPath, "", 5000, false, true, 0)
	if err != nil {
		t.Fatalf("openAVReaderEx failed: %v", err)
	}
	params := r.VideoStreamParams()
	var pkts []VideoPacket
	for {
		evType, img, _, pkt := r.ReadEvent()
		if evType == avEventVideo {
			img.Cleanup()
		} else if evType == avEventVideoPacket {
			pkts = append(pkts, pkt)
		} else if evType == avEventEOF || evType == avEventError {
			break
		}
	}
	r.Close()

	outPath := filepath.Join(tmpDir, "out_hevc.mp4")
	w, err := openAVWriterPassthrough(outPath, params, AudioFormat{})
	if err != nil {
		t.Fatalf("openAVWriterPassthrough HEVC failed: %v", err)
	}
	for _, pkt := range pkts {
		if err := w.WriteVideoPacket(pkt, pkt.PTS, pkt.DTS); err != nil {
			_ = w.Close()
			t.Fatalf("WriteVideoPacket HEVC failed: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close HEVC failed: %v", err)
	}

	assertFFmpegDecodesCleanly(t, outPath)
	probeCmd := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=codec_name,codec_tag_string", "-of", "json", outPath)
	probeOut, err := probeCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe failed: %v\n%s", err, string(probeOut))
	}
	var res struct {
		Streams []struct {
			CodecName      string `json:"codec_name"`
			CodecTagString string `json:"codec_tag_string"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(probeOut, &res); err != nil || len(res.Streams) == 0 {
		t.Fatalf("unexpected ffprobe output: %s", string(probeOut))
	}
	if res.Streams[0].CodecName != "hevc" || res.Streams[0].CodecTagString != "hvc1" {
		t.Fatalf("expected hevc/hvc1 for Apple/Safari compatibility, got %+v", res.Streams[0])
	}
}

func TestTranscodePortableCancellation(t *testing.T) {
	tmpDir := t.TempDir()
	srcPath := filepath.Join(tmpDir, "long_src.mp4")
	generateHighFPSMedia(t, srcPath, 640, 360, 30, 30, 8, false)

	// 1. Pre-cancelled context returns immediately without creating files.
	preCtx, preCancel := context.WithCancel(context.Background())
	preCancel()
	dstPre := filepath.Join(tmpDir, "pre_cancelled.mp4")
	if err := TranscodePortableFileWithContext(preCtx, srcPath, dstPre, "avc1", 320, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for pre-cancelled ctx, got %v", err)
	}
	if _, err := os.Stat(dstPre); !os.IsNotExist(err) {
		t.Fatalf("expected no output file for pre-cancelled transcode")
	}

	// 2. Mid-transcode cancellation aborts promptly and cleans up .tmp file.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	dstMid := filepath.Join(tmpDir, "mid_cancelled.mp4")
	start := time.Now()
	err := TranscodePortableFileWithContext(ctx, srcPath, dstMid, "avc1", 320, false)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		// On a very fast machine an 8s 360p clip might finish within 20ms; only fail if it errored unexpectedly.
		if err != nil {
			t.Fatalf("expected deadline/cancel error, got %v", err)
		}
	} else {
		if elapsed > 2*time.Second {
			t.Fatalf("transcode cancellation took too long: %v", elapsed)
		}
		if _, statErr := os.Stat(dstMid); !os.IsNotExist(statErr) {
			t.Fatalf("expected cancelled transcode not to leave final file %s", dstMid)
		}
		tmpSibling := filepath.Join(tmpDir, "mid_cancelled.tmp.mp4")
		if _, statErr := os.Stat(tmpSibling); !os.IsNotExist(statErr) {
			t.Fatalf("expected cancelled transcode to remove temp file %s", tmpSibling)
		}
	}

	// 3. VideoWriter.CancelPortableTranscodes skips queued jobs and exits promptly.
	outDir := filepath.Join(tmpDir, "vw_cancel")
	if err := os.MkdirAll(outDir, 0755); err != nil {
		t.Fatal(err)
	}
	vw := NewVideoWriter("cancel_cam", outDir, "avc1", "mp4", 2, 0, 5, 10, 10, false, true, true, 0)
	vw.SetAsyncPortable(true)
	vw.Start()
	for i := 0; i < 5; i++ {
		vw.portableJobs <- portableTranscodeJob{
			fullPath:     srcPath,
			portablePath: filepath.Join(outDir, "queued_"+strconv.Itoa(i)+"_Portable.mp4"),
			codec:        "avc1",
			targetWidth:  320,
		}
	}
	vw.CancelPortableTranscodes()
	closeStart := time.Now()
	vw.Close()
	vw.Wait()
	if elapsed := time.Since(closeStart); elapsed > 2*time.Second {
		t.Fatalf("VideoWriter close after CancelPortableTranscodes took too long: %v", elapsed)
	}
}

func TestPacketPassthroughContinuousFallbackRecovery(t *testing.T) {
	tmpDir := t.TempDir()
	inPath := filepath.Join(tmpDir, "in_recov.mp4")
	generateHighFPSMedia(t, inPath, 320, 240, 30, 15, 2, false)

	r, err := openAVReaderEx(inPath, "", 5000, false, true, 0)
	if err != nil {
		t.Fatalf("openAVReaderEx failed: %v", err)
	}
	params := r.VideoStreamParams()
	var pkts []VideoPacket
	for {
		evType, img, _, pkt := r.ReadEvent()
		if evType == avEventVideo {
			img.Cleanup()
		} else if evType == avEventVideoPacket {
			pkts = append(pkts, pkt)
		} else if evType == avEventEOF || evType == avEventError {
			break
		}
	}
	r.Close()

	outDir := filepath.Join(tmpDir, "out")
	if err := os.MkdirAll(outDir, 0755); err != nil {
		t.Fatal(err)
	}
	// Continuous mode (ActivityImage, maxSec=1, portableOnly=true)
	vw := NewVideoWriter("cont_recov", outDir, "avc1", "mp4", 2, 0, 5, 1, 10, false, true, false, ActivityImage)
	vw.passthroughRetryCooldown = 50 * time.Millisecond
	vw.SetPassthrough(true)
	vw.SetVideoStreamParams(params)
	// Simulate an active fallback with cooldown (e.g. after transient open error) while continuous stays triggered.
	vw.setPassthroughFallback(true, 50*time.Millisecond)
	vw.Start()
	vw.Trigger()

	// Feed decoded frames for ~1.3s so an encoded fallback clip opens and exceeds maxSec=1.
	for i := 0; i < 14; i++ {
		mat := gocv.NewMatWithSize(240, 320, gocv.MatTypeCV8UC3)
		img := NewImage(mat)
		img.SetPTS(time.Duration(i) * 100 * time.Millisecond)
		vw.Send(*NewProcessedImage(*img))
		time.Sleep(100 * time.Millisecond)
	}
	if vw.shouldUsePassthrough() {
		t.Fatalf("expected writer to still be in fallback before recovery keyframe arrives")
	}

	// Send real compressed packets starting with a keyframe while continuous recording is still active.
	for i := 0; i < 30 && i < len(pkts); i++ {
		vw.SendVideoPacket(pkts[i])
		time.Sleep(5 * time.Millisecond)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !vw.shouldUsePassthrough() {
		time.Sleep(10 * time.Millisecond)
	}
	if !vw.shouldUsePassthrough() {
		vw.Close()
		vw.Wait()
		t.Fatalf("expected continuous VideoWriter to recover passthrough on segment rotation")
	}

	vw.Close()
	vw.Wait()

	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	var clips []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "_Portable.mp4") {
			clips = append(clips, filepath.Join(outDir, e.Name()))
		}
	}
	if len(clips) < 2 {
		t.Fatalf("expected >=2 clips (encoded fallback + recovered passthrough), got %d (%v)", len(clips), entries)
	}
	for _, c := range clips {
		assertFFmpegDecodesCleanly(t, c)
	}
}
