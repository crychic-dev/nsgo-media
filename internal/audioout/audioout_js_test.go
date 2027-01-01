package audioout

import (
	"errors"
	"testing"
)

// The web opens no device, and Open plays into a silent output instead.
func TestOpenFallsBackOnTheWeb(t *testing.T) {
	out, err := Open(func([]float32) {})
	if !errors.Is(err, errNoDevice) || out == nil {
		t.Fatalf("Open() = %v, %v, want a silent output and errNoDevice", out, err)
	}
	out.Close()
}
