package mediafile

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// writeAt writes a numbered clip of frames at rate frames a second, with a
// second of a stereo tone when the container takes audio.
func writeAt(t *testing.T, path string, w, h, rate, frames int, audio bool) {
	t.Helper()
	cfg := VideoConfig{Video: VideoStream{Width: w, Height: h, RateNum: rate}}
	if audio {
		cfg.Audio = &AudioStream{SampleRate: 48000, Channels: 2}
	}
	vw, err := CreateVideo(path, cfg)
	if err != nil {
		if errors.Is(err, ErrNoEncoder) {
			t.Skip(err)
		}
		t.Fatal(err)
	}
	abortOnFailure(t, vw)
	for i := range frames {
		if err := vw.WriteVideo(numbered(i, w, h, false)); err != nil {
			t.Fatal(err)
		}
	}
	if audio {
		if err := vw.WriteAudio(tone(48000*frames/rate, 48000, 2)); err != nil {
			t.Fatal(err)
		}
	}
	if err := vw.Close(); err != nil {
		t.Fatal(err)
	}
}

// transcode transcodes src into a file named name in a new directory, skipping the test when no encoder of the codec opens here.
func transcode(t *testing.T, src, name string, cfg TranscodeConfig) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), name)
	if err := Transcode(context.Background(), src, dst, cfg); err != nil {
		if errors.Is(err, ErrNoEncoder) {
			t.Skip(err)
		}
		t.Fatal(err)
	}
	return dst
}

func TestTranscodes(t *testing.T) {
	mustLoad(t)
	opus := filepath.Join(t.TempDir(), "opus.webm")
	writeAt(t, opus, 160, 96, 30, 30, true)
	for _, c := range []struct {
		name, src, dst         string
		videoCodec, audioCodec string
		w, h, frames           int
		duration               time.Duration
	}{
		// av.mkv's English AAC is copied.
		{"Matroska into MP4", filepath.Join(testdata(), "av.mkv"), "a.mp4", "h264", "aac", 160, 90, 50, 2 * time.Second},
		{"Matroska into WebM", filepath.Join(testdata(), "av.mkv"), "a.webm", "vp9", "opus", 160, 90, 50, 2 * time.Second},
		{"Opus into MP4", opus, "a.mp4", "h264", "aac", 160, 96, 30, time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := probe(t, transcode(t, c.src, c.dst, TranscodeConfig{}))
			if got.videoCodec != c.videoCodec || got.width != c.w || got.height != c.h || got.frames != c.frames {
				t.Errorf("%d pictures of %dx%d %s, want %d of %dx%d %s", got.frames, got.width, got.height, got.videoCodec, c.frames, c.w, c.h, c.videoCodec)
			}
			if got.audioCodec != c.audioCodec || got.audioRate != 48000 || got.audioChans < 1 || got.audioChans > 2 {
				t.Errorf("%s audio at %d Hz in %d channels, want %s at 48000 Hz", got.audioCodec, got.audioRate, got.audioChans, c.audioCodec)
			}
			if !near(got.videoDuration, c.duration, 50*time.Millisecond) || !near(got.audioDuration, c.duration, 50*time.Millisecond) || !near(got.audioStart, 0, 30*time.Millisecond) {
				t.Errorf("video of %v, audio of %v from %v, want both of %v from 0", got.videoDuration, got.audioDuration, got.audioStart, c.duration)
			}
		})
	}
}

func TestTranscodeKeepsEveryOtherPicture(t *testing.T) {
	mustLoad(t)
	const w, h, frames = 320, 240, 60
	src := filepath.Join(t.TempDir(), "60.mp4")
	writeAt(t, src, w, h, 60, frames, false)
	r, err := OpenVideo(transcode(t, src, "30.mp4", TranscodeConfig{MaxFrameRate: 30}), ReadConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if info := r.Info(); info.RateNum != 30 || info.RateDen != 1 {
		t.Errorf("%d/%d pictures a second, want 30", info.RateNum, info.RateDen)
	}
	var got []int
	for i := 0; ; i++ {
		img, at, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if want := time.Duration(i) * time.Second / 30; !near(at, want, time.Millisecond) {
			t.Errorf("picture %d at %v, want %v", i, at, want)
		}
		got = append(got, number(img))
	}
	var want []int
	for i := 0; i < frames; i += 2 {
		want = append(want, i)
	}
	if !slices.Equal(got, want) {
		t.Errorf("pictures %v, want %v", got, want)
	}
}

func TestTranscodeFitsMaxEdge(t *testing.T) {
	mustLoad(t)
	src := filepath.Join(t.TempDir(), "a.mp4")
	writeAt(t, src, 320, 240, 30, 10, false)
	for _, c := range []struct {
		edge, w, h int
	}{
		{0, 320, 240},
		{160, 160, 120},
		{100, 100, 74}, // 75 rounds down to even
		{1000, 320, 240},
	} {
		info, err := Probe(transcode(t, src, "b.mp4", TranscodeConfig{MaxEdge: c.edge}))
		if err != nil {
			t.Fatal(err)
		}
		if v := info.Video; v.Width != c.w || v.Height != c.h {
			t.Errorf("at most %d a side: %dx%d, want %dx%d", c.edge, v.Width, v.Height, c.w, c.h)
		}
	}
}

// trackMatrix is the display matrix, width and height of the MP4 file's first track header.
func trackMatrix(t *testing.T, path string) (matrix [9]int32, w, h int) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	be := binary.BigEndian
	var walk func(b []byte) bool
	walk = func(b []byte) bool {
		for len(b) >= 8 {
			n := int(be.Uint32(b))
			if n < 8 || n > len(b) {
				return false
			}
			switch body := b[8:n]; string(b[4:8]) {
			case "moov", "trak":
				if walk(body) {
					return true
				}
			case "tkhd":
				if body[0] != 0 {
					t.Fatal("a track header of version 1")
				}
				for i := range matrix {
					matrix[i] = int32(be.Uint32(body[40+4*i:]))
				}
				w, h = int(be.Uint32(body[76:])>>16), int(be.Uint32(body[80:])>>16)
				return true
			}
			b = b[n:]
		}
		return false
	}
	if !walk(data) {
		t.Fatal("no track header")
	}
	return matrix, w, h
}

func TestTranscodeKeepsRotation(t *testing.T) {
	mustLoad(t)
	// rotated.mp4 is 96×64, turned 90°.
	dst := transcode(t, filepath.Join(testdata(), "rotated.mp4"), "a.mp4", TranscodeConfig{MaxEdge: 48})
	info, err := Probe(dst)
	if err != nil {
		t.Fatal(err)
	}
	if v := info.Video; v.Width != 32 || v.Height != 48 || v.Rotation != 90 {
		t.Errorf("%dx%d turned %d°, want 32x48 turned 90°", v.Width, v.Height, v.Rotation)
	}
	// The turned picture moves right by its height, back to the origin, as a camera's does.
	matrix, w, h := trackMatrix(t, dst)
	if want := [9]int32{0, 1 << 16, 0, -1 << 16, 0, 0, 32 << 16, 0, 1 << 30}; matrix != want || w != 48 || h != 32 {
		t.Errorf("matrix %v for %dx%d, want %v for 48x32", matrix, w, h, want)
	}
}

func TestTranscodeToneMapsHDR(t *testing.T) {
	mustLoad(t)
	for _, name := range []string{"hdr10.mkv", "hlg.mkv"} {
		t.Run(name, func(t *testing.T) {
			src := filepath.Join(testdata(), name)
			dst := transcode(t, src, "sdr.mp4", TranscodeConfig{Quality: 95})
			in, err := ffmpeg.Open("file:"+dst, nil, new(atomic.Bool))
			if err != nil {
				t.Fatal(err)
			}
			video, _ := tracks(in)
			dec, err := ffmpeg.NewDecoder(video.Params(), video.TimeBase(), 0, "", 0)
			if err != nil {
				t.Fatal(err)
			}
			pkt, f := ffmpeg.NewPacket(), ffmpeg.NewFrame()
			for in.Format.ReadPacket(pkt) == nil && dec.Send(pkt) == nil && dec.Receive(f) != nil {
				pkt.Unref()
			}
			if f.HDR() || f.Width() == 0 {
				t.Errorf("a %dx%d picture, HDR %v, want an SDR one", f.Width(), f.Width(), f.HDR())
			}
			f.Free()
			pkt.Free()
			dec.Close()
			in.Close()
			// The SDR file shows what OpenVideo's tone mapping of the source shows.
			want, got := firstPicture(t, src), firstPicture(t, dst)
			if mean, _ := difference(got, want); mean > 3 {
				t.Errorf("the pictures differ by %.1f on average", mean)
			}
		})
	}
}

// firstPicture is the RGBA of the first picture OpenVideo reads of path.
func firstPicture(t *testing.T, path string) []byte {
	t.Helper()
	r, err := OpenVideo(path, ReadConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	img, _, err := r.Next()
	if err != nil {
		t.Fatal(err)
	}
	return slices.Clone(pixels(img))
}

func TestTranscodeReportsProgress(t *testing.T) {
	mustLoad(t)
	var done []time.Duration
	var total time.Duration
	transcode(t, filepath.Join(testdata(), "av.mkv"), "a.mp4", TranscodeConfig{Progress: func(d, all time.Duration) {
		done, total = append(done, d), all
	}})
	if len(done) != 50 || !slices.IsSorted(done) || done[0] != 0 || !near(done[49], 1960*time.Millisecond, time.Millisecond) || !near(total, 2*time.Second, 50*time.Millisecond) {
		t.Errorf("progress %v of %v, want 50 pictures 40ms apart of 2s", done, total)
	}
}

func TestTranscodeOnHardware(t *testing.T) {
	mustLoad(t)
	got := probe(t, transcode(t, filepath.Join(testdata(), "av.mkv"), "a.mp4", TranscodeConfig{Hardware: true}))
	if got.frames != 50 || got.width != 160 || got.height != 90 {
		t.Errorf("%d pictures of %dx%d, want 50 of 160x90", got.frames, got.width, got.height)
	}
}

func TestTranscodeCancels(t *testing.T) {
	mustLoad(t)
	src := filepath.Join(testdata(), "av.mkv")
	for _, early := range []bool{true, false} {
		dir := t.TempDir()
		ctx, cancel := context.WithCancel(context.Background())
		if early {
			cancel()
		}
		err := Transcode(ctx, src, filepath.Join(dir, "a.mp4"), TranscodeConfig{Progress: func(time.Duration, time.Duration) { cancel() }})
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled early %v: %v, want context.Canceled", early, err)
		}
		if names := leftovers(t, dir); len(names) != 0 {
			t.Errorf("cancelled early %v: left %v", early, names)
		}
	}
}

func TestTranscodeInPlace(t *testing.T) {
	mustLoad(t)
	path := filepath.Join(t.TempDir(), "a.mp4")
	writeAt(t, path, 320, 240, 30, 30, true)
	if err := Transcode(context.Background(), path, path, TranscodeConfig{MaxEdge: 160}); err != nil {
		t.Fatal(err)
	}
	if got := probe(t, path); got.width != 160 || got.height != 120 || got.frames != 30 || got.audioCodec != "aac" {
		t.Errorf("%d pictures of %dx%d with %s audio, want 30 of 160x120 with AAC", got.frames, got.width, got.height, got.audioCodec)
	}
	if names := leftovers(t, filepath.Dir(path)); len(names) != 1 {
		t.Errorf("left %v", names)
	}
}

func TestTranscodeRefuses(t *testing.T) {
	mustLoad(t)
	src := filepath.Join(testdata(), "av.mkv")
	for _, c := range []struct {
		name, src, dst string
		cfg            TranscodeConfig
		want           string
	}{
		{"an unknown container", src, "a.mkv", TranscodeConfig{}, "no container"},
		{"VP9 in MP4", src, "a.mp4", TranscodeConfig{Codec: VP9}, "does not take"},
		{"a negative longest side", src, "a.mp4", TranscodeConfig{MaxEdge: -1}, "negative"},
		{"a quality past 100", src, "a.mp4", TranscodeConfig{Quality: 101}, "quality"},
		{"no video", filepath.Join(testdata(), "dash-audio.m4a"), "a.mp4", TranscodeConfig{}, "no video track"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			err := Transcode(context.Background(), c.src, filepath.Join(dir, c.dst), c.cfg)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%v, want an error saying %q", err, c.want)
			}
			if names := leftovers(t, dir); len(names) != 0 {
				t.Errorf("left %v", names)
			}
		})
	}
}
