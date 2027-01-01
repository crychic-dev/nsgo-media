package codec

import (
	"runtime"
	"strconv"
	"sync"
	"unsafe"

	"github.com/nsgo-dev/nsgo-media/internal/ffi"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// libopus, where it is a library of its own beside FFmpeg's (as FFmpeg
// builds that link it dynamically have it), decodes for loss recovery:
// FFmpeg's decoders recover nothing from the next packet's redundancy and
// conceal no lost packet, which a call over a lossy network needs.
var (
	opusOnce           sync.Once
	opusLib            uintptr
	opusDecoderCreate  func(rate, channels int32, err *int32) uintptr
	opusDecodeFloat    func(st uintptr, data unsafe.Pointer, n int32, pcm unsafe.Pointer, frameSize, fec int32) int32
	opusDecoderDestroy func(st uintptr)
)

// opusLibraryNames are the files libopus may have on goos: on Windows, a
// MinGW build's name, then an MSVC build's.
func opusLibraryNames(goos string) []string {
	switch goos {
	case "darwin":
		return []string{"libopus.0.dylib"}
	case "ios":
		return []string{"libopus.framework/libopus"}
	case "windows":
		return []string{"libopus-0.dll", "opus.dll"}
	case "android":
		return []string{"libopus.so"}
	}
	return []string{"libopus.so.0"}
}

// loadLibopus opens libopus, reporting whether it is there. FFmpeg's
// libraries load first, since libopus is looked for beside them.
func loadLibopus() bool {
	opusOnce.Do(func() {
		if ffmpeg.Load() != nil {
			return
		}
		h, err := ffmpeg.OpenLibrary(opusLibraryNames(runtime.GOOS)...)
		if err != nil {
			return
		}
		for _, name := range []string{"opus_decoder_create", "opus_decode_float", "opus_decoder_destroy"} {
			if _, err := ffmpeg.Symbol(h, name); err != nil {
				return
			}
		}
		ffi.RegisterLibFunc(&opusDecoderCreate, h, "opus_decoder_create")
		ffi.RegisterLibFunc(&opusDecodeFloat, h, "opus_decode_float")
		ffi.RegisterLibFunc(&opusDecoderDestroy, h, "opus_decoder_destroy")
		opusLib = h
	})
	return opusLib != 0
}

// lossDecoder is a libopus decoder.
type lossDecoder struct {
	st       uintptr
	channels int
	maxFrame int // 120 ms, the longest packet
}

func newLossDecoder(rate, channels int) *lossDecoder {
	if !loadLibopus() {
		return nil
	}
	var e int32
	st := opusDecoderCreate(int32(rate), int32(channels), &e)
	if st == 0 || e != 0 {
		return nil
	}
	return &lossDecoder{st: st, channels: channels, maxFrame: rate * 120 / 1000}
}

// decode decodes packet, or, with fec, the redundancy in it for the packet
// before, which a nil packet conceals.
func (d *lossDecoder) decode(packet []byte, fec bool, samples int) ([]float32, error) {
	if samples <= 0 {
		samples = d.maxFrame
	}
	out := make([]float32, samples*d.channels)
	var data unsafe.Pointer
	if len(packet) > 0 {
		data = unsafe.Pointer(&packet[0])
	}
	flag := int32(0)
	if fec {
		flag = 1
	}
	n := opusDecodeFloat(d.st, data, int32(len(packet)), unsafe.Pointer(&out[0]), int32(samples), flag)
	runtime.KeepAlive(packet)
	if n < 0 {
		return nil, errOpus(n)
	}
	return out[:int(n)*d.channels], nil
}

func (d *lossDecoder) close() {
	if d.st != 0 {
		opusDecoderDestroy(d.st)
		d.st = 0
	}
}

type errOpus int32

func (e errOpus) Error() string { return "codec: libopus error " + strconv.Itoa(int(e)) }
