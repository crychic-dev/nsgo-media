package ffmpeg

import "testing"

func TestLoadFailsOnTheWeb(t *testing.T) {
	if err := Load(); err == nil {
		t.Fatal("FFmpeg loaded on the web")
	}
}
