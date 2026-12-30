package codec

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// A libopus in the directory FFmpeg's libraries loaded from decodes, though
// the system's search does not find it there.
func TestOpusLoadsBesideFFmpeg(t *testing.T) {
	if err := ffmpeg.Load(); err != nil {
		t.Skip(err)
	}
	for _, name := range opusLibraryNames(runtime.GOOS) {
		path := filepath.Join(ffmpeg.Dir(), name)
		if _, err := os.Stat(path); ffmpeg.Dir() == "" || err != nil {
			continue
		}
		dec, err := NewAudioDecoder(AudioDecoderConfig{Channels: 1})
		if err != nil {
			t.Fatal(err)
		}
		defer dec.Close()
		if dec.loss == nil {
			t.Fatalf("%s does not decode", path)
		}
		return
	}
	t.Skip("no libopus beside FFmpeg")
}
