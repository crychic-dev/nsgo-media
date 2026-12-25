package audioout

import (
	"errors"
	"fmt"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// The Android backend is an AAudio stream (Android 8.0) of float32 stereo
// at 48 kHz, which an nsgo app's Go process opens itself, apart from the
// Java runtime. A goroutine fills a period and writes it, the write
// blocking while the stream's buffer is full, as the Linux backend's does.

const (
	aaRate           = 48000
	aaChannels       = 2
	aaPeriod         = 480 // frames, 10 ms
	aaFormatFloat    = 2   // AAUDIO_FORMAT_PCM_FLOAT
	aaUsageMedia     = 1   // AAUDIO_USAGE_MEDIA
	aaContentMovie   = 3   // AAUDIO_CONTENT_TYPE_MOVIE
	aaPerformanceOff = 10  // AAUDIO_PERFORMANCE_MODE_NONE
	aaWriteTimeout   = int64(100_000_000)
)

var (
	aaOnce sync.Once
	aaErr  error

	aaCreateStreamBuilder   func(builder *uintptr) int32
	aaBuilderSetFormat      func(b uintptr, format int32)
	aaBuilderSetChannels    func(b uintptr, n int32)
	aaBuilderSetSampleRate  func(b uintptr, rate int32)
	aaBuilderSetPerformance func(b uintptr, mode int32)
	aaBuilderSetUsage       func(b uintptr, usage int32)
	aaBuilderSetContentType func(b uintptr, content int32)
	aaBuilderOpenStream     func(b uintptr, stream *uintptr) int32
	aaBuilderDelete         func(b uintptr) int32
	aaStreamRequestStart    func(s uintptr) int32
	aaStreamRequestPause    func(s uintptr) int32
	aaStreamRequestStop     func(s uintptr) int32
	aaStreamWrite           func(s uintptr, buf unsafe.Pointer, frames int32, timeout int64) int32
	aaStreamGetFramesRead   func(s uintptr) int64
	aaStreamClose           func(s uintptr) int32
	aaConvertResultToText   func(result int32) string
)

func loadAAudio() error {
	aaOnce.Do(func() {
		lib, err := purego.Dlopen("libaaudio.so", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			aaErr = err
			return
		}
		for name, fn := range map[string]any{
			"AAudio_createStreamBuilder":             &aaCreateStreamBuilder,
			"AAudioStreamBuilder_setFormat":          &aaBuilderSetFormat,
			"AAudioStreamBuilder_setChannelCount":    &aaBuilderSetChannels,
			"AAudioStreamBuilder_setSampleRate":      &aaBuilderSetSampleRate,
			"AAudioStreamBuilder_setPerformanceMode": &aaBuilderSetPerformance,
			"AAudioStreamBuilder_setUsage":           &aaBuilderSetUsage,
			"AAudioStreamBuilder_setContentType":     &aaBuilderSetContentType,
			"AAudioStreamBuilder_openStream":         &aaBuilderOpenStream,
			"AAudioStreamBuilder_delete":             &aaBuilderDelete,
			"AAudioStream_requestStart":              &aaStreamRequestStart,
			"AAudioStream_requestPause":              &aaStreamRequestPause,
			"AAudioStream_requestStop":               &aaStreamRequestStop,
			"AAudioStream_write":                     &aaStreamWrite,
			"AAudioStream_getFramesRead":             &aaStreamGetFramesRead,
			"AAudioStream_close":                     &aaStreamClose,
			"AAudio_convertResultToText":             &aaConvertResultToText,
		} {
			purego.RegisterLibFunc(fn, lib, name)
		}
	})
	return aaErr
}

type aaudio struct {
	s       uintptr
	fill    Fill
	mu      sync.Mutex
	cond    *sync.Cond
	paused  bool
	closed  bool
	written int64 // frames written to the stream
	wg      sync.WaitGroup
}

func open(fill Fill) (Output, error) {
	if err := loadAAudio(); err != nil {
		return nil, err
	}
	var b uintptr
	if r := aaCreateStreamBuilder(&b); r != 0 {
		return nil, fmt.Errorf("audioout: AAudio_createStreamBuilder: %s", aaConvertResultToText(r))
	}
	aaBuilderSetFormat(b, aaFormatFloat)
	aaBuilderSetChannels(b, aaChannels)
	aaBuilderSetSampleRate(b, aaRate)
	aaBuilderSetPerformance(b, aaPerformanceOff)
	aaBuilderSetUsage(b, aaUsageMedia)
	aaBuilderSetContentType(b, aaContentMovie)
	var s uintptr
	r := aaBuilderOpenStream(b, &s)
	aaBuilderDelete(b)
	if r != 0 {
		return nil, fmt.Errorf("audioout: AAudioStreamBuilder_openStream: %s", aaConvertResultToText(r))
	}
	if r := aaStreamRequestStart(s); r != 0 {
		aaStreamClose(s)
		return nil, fmt.Errorf("audioout: AAudioStream_requestStart: %s", aaConvertResultToText(r))
	}
	a := &aaudio{s: s, fill: fill}
	a.cond = sync.NewCond(&a.mu)
	a.wg.Add(1)
	go a.run()
	return a, nil
}

func (a *aaudio) run() {
	defer a.wg.Done()
	buf := make([]float32, aaPeriod*aaChannels)
	for {
		a.mu.Lock()
		for a.paused && !a.closed {
			a.cond.Wait()
		}
		closed := a.closed
		a.mu.Unlock()
		if closed {
			return
		}
		a.fill(buf)
		for off := 0; off < aaPeriod; {
			n := aaStreamWrite(a.s, unsafe.Pointer(&buf[off*aaChannels]), int32(aaPeriod-off), aaWriteTimeout)
			if n < 0 {
				return
			}
			off += int(n)
			a.mu.Lock()
			a.written += int64(n)
			closed := a.closed
			a.mu.Unlock()
			if closed {
				return
			}
		}
	}
}

func (a *aaudio) Rate() int     { return aaRate }
func (a *aaudio) Channels() int { return aaChannels }

// Played is the frames the device read, which never passes those written:
// the read position stops while the stream is paused.
func (a *aaudio) Played() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return a.written
	}
	return min(max(aaStreamGetFramesRead(a.s), 0), a.written)
}

func (a *aaudio) SetPaused(paused bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if paused == a.paused || a.closed {
		return
	}
	a.paused = paused
	if paused {
		aaStreamRequestPause(a.s)
	} else {
		aaStreamRequestStart(a.s)
	}
	a.cond.Broadcast()
}

func (a *aaudio) Close() {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	a.closed = true
	a.cond.Broadcast()
	a.mu.Unlock()
	aaStreamRequestStop(a.s)
	a.wg.Wait()
	aaStreamClose(a.s)
}

// openIEC refuses IEC 61937 streams: a phone has no receiver to pass them
// to.
func openIEC(IEC, FillIEC) (Output, error) {
	return nil, errors.New("audioout: no IEC 61937 passthrough on Android")
}
