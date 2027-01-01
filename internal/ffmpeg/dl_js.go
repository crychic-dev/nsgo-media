package ffmpeg

import (
	"errors"
	"fmt"
)

// The web opens no shared library, so Load fails and every decoder with it.
func dlopen(path string) (uintptr, error) {
	return 0, fmt.Errorf("%s: %w", path, errors.ErrUnsupported)
}

func dlsym(uintptr, string) (uintptr, error) { return 0, errors.ErrUnsupported }
