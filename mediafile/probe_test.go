package mediafile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProbe(t *testing.T) {
	mustLoad(t)
	for _, c := range []struct {
		file, format string
		duration     time.Duration
		video        *VideoInfo
		audio        *AudioInfo
	}{
		{
			file: "av.mkv", format: "matroska", duration: 2 * time.Second,
			video: &VideoInfo{Codec: "h264", Width: 160, Height: 90, RateNum: 25, RateDen: 1},
			audio: &AudioInfo{Codec: "aac", SampleRate: 48000},
		},
		{
			file: "rotated.mp4", format: "mp4", duration: time.Second,
			video: &VideoInfo{Codec: "h264", Width: 64, Height: 96, Rotation: 90, RateNum: 30, RateDen: 1},
		},
		{file: "dash-audio.m4a", format: "mp4", duration: 2 * time.Second, audio: &AudioInfo{Codec: "aac", SampleRate: 48000}},
	} {
		t.Run(c.file, func(t *testing.T) {
			info, err := Probe(filepath.Join(testdata(), c.file))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(info.Format, c.format) || !near(info.Duration, c.duration, 50*time.Millisecond) || info.Bitrate <= 0 {
				t.Errorf("a %q file of %v at %d bit/s, want %s for %v", info.Format, info.Duration, info.Bitrate, c.format, c.duration)
			}
			switch v := info.Video; {
			case (v == nil) != (c.video == nil):
				t.Errorf("video %+v, want %+v", v, c.video)
			case v != nil:
				w := c.video
				if v.Codec != w.Codec || v.Width != w.Width || v.Height != w.Height || v.Rotation != w.Rotation || v.RateNum != w.RateNum || v.RateDen != w.RateDen {
					t.Errorf("video %+v, want %+v", *v, *w)
				}
				if !near(v.Duration, c.duration, 50*time.Millisecond) {
					t.Errorf("video of %v, want %v", v.Duration, c.duration)
				}
			}
			switch a := info.Audio; {
			case (a == nil) != (c.audio == nil):
				t.Errorf("audio %+v, want %+v", a, c.audio)
			case a != nil:
				// MP4 keeps a track's bit rate, Matroska none.
				if a.Codec != c.audio.Codec || a.SampleRate != c.audio.SampleRate || a.Channels < 1 || (a.Bitrate > 0) != (c.format == "mp4") {
					t.Errorf("audio %+v, want %s at %d Hz", *a, c.audio.Codec, c.audio.SampleRate)
				}
				if !near(a.Duration, c.duration, 50*time.Millisecond) {
					t.Errorf("audio of %v, want %v", a.Duration, c.duration)
				}
			}
		})
	}
}

func TestProbeRefuses(t *testing.T) {
	mustLoad(t)
	dir := t.TempDir()
	junk := filepath.Join(dir, "junk.mp4")
	if err := os.WriteFile(junk, []byte("not a media file"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{junk, filepath.Join(dir, "missing.mp4")} {
		if info, err := Probe(path); err == nil {
			t.Errorf("Probe(%s) = %+v, want an error", filepath.Base(path), info)
		}
	}
}
