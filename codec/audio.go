package codec

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"
	"unsafe"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// Opus is the Opus audio codec, for interactive audio alongside H264 video.
const Opus = "opus"

// opusEncoder is the FFmpeg encoder behind Opus: libopus, linked into the
// bundled libavcodec under its BSD license. Its decoder is FFmpeg's own.
const opusEncoder = "libopus"

// opusRates are the sample rates an Opus encoder takes.
var opusRates = []int{8000, 12000, 16000, 24000, 48000}

// opusFrameDurations are the durations of one Opus frame.
var opusFrameDurations = []time.Duration{
	2500 * time.Microsecond,
	5 * time.Millisecond,
	10 * time.Millisecond,
	20 * time.Millisecond,
	40 * time.Millisecond,
	60 * time.Millisecond,
}

// AudioEncoderConfig configures a low-latency audio encoder.
type AudioEncoderConfig struct {
	// Codec is the target codec name; defaults to Opus when empty.
	Codec string
	// SampleRate is the input's rate in Hz: 8000, 12000, 16000, 24000 or
	// 48000; defaults to 48000.
	SampleRate int
	// Channels is 1 (mono) or 2 (stereo); defaults to 2.
	Channels int
	// BitRate is the target bit rate in bits per second, from 500 to
	// 256000 a channel; defaults to 32000 a channel.
	BitRate int
	// FrameDuration is the audio each packet holds: 2.5, 5, 10, 20, 40 or
	// 60 ms; defaults to 10 ms. Shorter frames lower the latency and raise
	// the overhead per second.
	FrameDuration time.Duration
	// Application is how libopus codes: LowDelay, the default, codes all
	// audio alike with 2.5 ms of lookahead; Voice favours speech over a
	// lossy network, and Music other sound, each with 6.5 ms.
	Application Application
	// FEC codes each Voice packet with a coarse copy of the one before,
	// which a decoder recovers a lost packet from (AudioDecoder.DecodeLost).
	FEC bool
	// DTX sends a packet only every 400 ms of silence.
	DTX bool
	// PacketLoss is the percentage of packets the network is expected to
	// lose, which FEC spends bits on.
	PacketLoss int
}

// Application is how an Opus encoder codes.
type Application int

const (
	// LowDelay is CELT only, for the lowest latency.
	LowDelay Application = iota
	// Voice favours speech, as calls carry.
	Voice
	// Music favours other sound, such as a shared screen's.
	Music
)

// AudioPacket is one encoded audio frame.
type AudioPacket struct {
	Data []byte
	// PTS is the position of the frame's first sample, counted in samples
	// a channel at the encoder's sample rate from the first sample encoded.
	PTS int64
	// Samples is the samples a channel the frame holds.
	Samples int
}

// AudioEncoder encodes interleaved PCM into Opus packets for interactive
// streaming: libopus in its restricted low-delay mode (CELT only, 2.5 ms of
// lookahead) with constrained VBR, which keeps each second near the bit
// rate, one packet for each frame of FrameSize samples a channel.
// It is not safe for concurrent use.
type AudioEncoder struct {
	cfg       AudioEncoderConfig
	enc       *ffmpeg.Encoder
	frame     *ffmpeg.Frame
	pkt       *ffmpeg.Packet
	format    int32
	planar    bool
	s16       bool
	frameSize int
	pending   []float32 // samples not yet a whole frame
	scratch   []float32 // int16 input converted to float32
	pts       int64
	sent      []int64 // PTS of frames sent and not yet received as packets
	reopen    bool
	closed    bool
}

// NewAudioEncoder opens a low-latency audio encoder for cfg.
func NewAudioEncoder(cfg AudioEncoderConfig) (*AudioEncoder, error) {
	if cfg.Codec == "" {
		cfg.Codec = Opus
	}
	if cfg.Codec != Opus {
		return nil, fmt.Errorf("codec: unsupported audio codec %q", cfg.Codec)
	}
	if cfg.SampleRate == 0 {
		cfg.SampleRate = 48000
	}
	if !slices.Contains(opusRates, cfg.SampleRate) {
		return nil, fmt.Errorf("codec: Opus takes no sample rate of %d Hz", cfg.SampleRate)
	}
	if cfg.Channels == 0 {
		cfg.Channels = 2
	}
	if cfg.Channels != 1 && cfg.Channels != 2 {
		return nil, fmt.Errorf("codec: %d channels must be 1 or 2", cfg.Channels)
	}
	if cfg.BitRate == 0 {
		cfg.BitRate = 32000 * cfg.Channels
	}
	if err := checkAudioBitRate(cfg.BitRate, cfg.Channels); err != nil {
		return nil, err
	}
	if cfg.FrameDuration == 0 {
		cfg.FrameDuration = 10 * time.Millisecond
	}
	if !slices.Contains(opusFrameDurations, cfg.FrameDuration) {
		return nil, fmt.Errorf("codec: Opus takes no frame duration of %v", cfg.FrameDuration)
	}
	if err := ffmpeg.Load(); err != nil {
		return nil, err
	}
	if !ffmpeg.HasEncoder(opusEncoder) {
		return nil, fmt.Errorf("codec: the FFmpeg libraries have no %s encoder", opusEncoder)
	}

	e := &AudioEncoder{cfg: cfg, format: -1}
	formats := ffmpeg.EncoderSampleFormats(opusEncoder)
	for _, want := range []string{"flt", "fltp", "s16"} {
		if f := ffmpeg.SampleFormat(want); formats == nil || slices.Contains(formats, f) {
			e.format = f
			break
		}
	}
	if e.format < 0 {
		return nil, fmt.Errorf("codec: %s takes no float or 16-bit samples", opusEncoder)
	}
	e.planar = ffmpeg.SampleFormatPlanar(e.format)
	e.s16 = ffmpeg.SampleFormatName(e.format) == "s16"

	var err error
	if e.enc, err = e.open(); err != nil {
		return nil, err
	}
	if e.frameSize = e.enc.FrameSize(); e.frameSize <= 0 {
		e.frameSize = int(int64(cfg.SampleRate) * int64(cfg.FrameDuration) / int64(time.Second))
	}
	e.frame, e.pkt = ffmpeg.NewFrame(), ffmpeg.NewPacket()
	if e.frame == nil || e.pkt == nil {
		e.Close()
		return nil, errors.New("codec: out of memory")
	}
	return e, nil
}

func (e *AudioEncoder) open() (*ffmpeg.Encoder, error) {
	ms := float64(e.cfg.FrameDuration) / float64(time.Millisecond)
	opts := map[string]string{
		"application":    "lowdelay",
		"vbr":            "constrained",
		"frame_duration": strconv.FormatFloat(ms, 'f', -1, 64),
	}
	switch e.cfg.Application {
	case Voice:
		opts["application"], opts["vbr"] = "voip", "on"
	case Music:
		opts["application"], opts["vbr"] = "audio", "on"
	}
	if e.cfg.FEC {
		opts["fec"] = "1"
	}
	if e.cfg.DTX {
		opts["dtx"] = "1"
	}
	if e.cfg.PacketLoss > 0 {
		opts["packet_loss"] = strconv.Itoa(min(e.cfg.PacketLoss, 100))
	}
	return ffmpeg.NewAudioEncoder(ffmpeg.AudioEncoderConfig{
		Name:         opusEncoder,
		SampleRate:   e.cfg.SampleRate,
		Channels:     e.cfg.Channels,
		SampleFormat: e.format,
		BitRate:      int64(e.cfg.BitRate),
		Options:      opts,
	})
}

func checkAudioBitRate(bps, channels int) error {
	if bps < 500 || bps > 256000*channels {
		return fmt.Errorf("codec: bit rate %d must be from 500 to %d", bps, 256000*channels)
	}
	return nil
}

// SampleRate is the input's rate in Hz.
func (e *AudioEncoder) SampleRate() int { return e.cfg.SampleRate }

// Channels is the input's channel count.
func (e *AudioEncoder) Channels() int { return e.cfg.Channels }

// FrameSize is the samples a channel each packet holds.
func (e *AudioEncoder) FrameSize() int { return e.frameSize }

// FrameDuration is the audio each packet holds.
func (e *AudioEncoder) FrameDuration() time.Duration { return e.cfg.FrameDuration }

// BitRate is the target bit rate in bits per second.
func (e *AudioEncoder) BitRate() int { return e.cfg.BitRate }

// SetBitRate changes the target bit rate (in bits per second) from the
// next frame. libopus takes no new rate while it runs, so the encoder
// opens again: a decoder follows without a reset, its output missing the
// 2.5 ms of lookahead the closed encoder held.
func (e *AudioEncoder) SetBitRate(bps int) error {
	if e.closed {
		return errors.New("codec: audio encoder is closed")
	}
	if err := checkAudioBitRate(bps, e.cfg.Channels); err != nil {
		return err
	}
	if bps != e.cfg.BitRate {
		e.cfg.BitRate = bps
		e.reopen = true
	}
	return nil
}

// Encode takes interleaved float32 samples from -1 to 1, of any length
// that is a whole number of samples a channel, and returns a packet for
// each whole frame they complete; the rest waits for the next call.
// Passing exactly FrameSize samples a channel returns one packet.
func (e *AudioEncoder) Encode(pcm []float32) ([]AudioPacket, error) {
	if e.closed {
		return nil, errors.New("codec: audio encoder is closed")
	}
	if len(pcm)%e.cfg.Channels != 0 {
		return nil, fmt.Errorf("codec: %d samples are no whole number of %d-channel samples", len(pcm), e.cfg.Channels)
	}
	frame := e.frameSize * e.cfg.Channels
	totalFrames := (len(e.pending) + len(pcm)) / frame
	if totalFrames == 0 {
		e.pending = append(e.pending, pcm...)
		return nil, nil
	}
	out := make([]AudioPacket, 0, totalFrames)
	if len(e.pending) > 0 {
		need := min(frame-len(e.pending), len(pcm))
		e.pending = append(e.pending, pcm[:need]...)
		pcm = pcm[need:]
		var err error
		if out, err = e.encodeFrame(out, e.pending); err != nil {
			return out, err
		}
		e.pending = e.pending[:0]
	}
	for len(pcm) >= frame {
		var err error
		if out, err = e.encodeFrame(out, pcm[:frame]); err != nil {
			return out, err
		}
		pcm = pcm[frame:]
	}
	e.pending = append(e.pending, pcm...)
	return out, nil
}

// EncodeInt16 is Encode for interleaved signed 16-bit samples.
func (e *AudioEncoder) EncodeInt16(pcm []int16) ([]AudioPacket, error) {
	if e.closed {
		return nil, errors.New("codec: audio encoder is closed")
	}
	e.scratch = slices.Grow(e.scratch[:0], len(pcm))[:len(pcm)]
	if len(pcm) > 0 {
		const inv32768 = float32(1.0 / 32768.0)
		dst := e.scratch
		n := len(pcm)
		_ = dst[n-1]
		i := 0
		for ; i+3 < n; i += 4 {
			dst[i] = float32(pcm[i]) * inv32768
			dst[i+1] = float32(pcm[i+1]) * inv32768
			dst[i+2] = float32(pcm[i+2]) * inv32768
			dst[i+3] = float32(pcm[i+3]) * inv32768
		}
		for ; i < n; i++ {
			dst[i] = float32(pcm[i]) * inv32768
		}
	}
	return e.Encode(e.scratch)
}

// Flush encodes the samples waiting for a whole frame, padded with
// silence, and returns their packet, or none when none wait.
func (e *AudioEncoder) Flush() ([]AudioPacket, error) {
	if e.closed {
		return nil, errors.New("codec: audio encoder is closed")
	}
	if len(e.pending) == 0 {
		return nil, nil
	}
	frame := e.frameSize * e.cfg.Channels
	e.pending = append(e.pending, make([]float32, frame-len(e.pending))...)
	out, err := e.encodeFrame(nil, e.pending)
	e.pending = e.pending[:0]
	return out, err
}

// encodeFrame encodes one whole frame of samples and appends the packets
// the encoder gives to out.
func (e *AudioEncoder) encodeFrame(out []AudioPacket, samples []float32) ([]AudioPacket, error) {
	if e.reopen {
		enc, err := e.open()
		if err != nil {
			return out, fmt.Errorf("codec: apply bit rate: %w", err)
		}
		e.enc.Close()
		e.enc = enc
		e.sent = e.sent[:0]
		e.reopen = false
	}
	ch := e.cfg.Channels
	n := len(samples) / ch
	// A new buffer each frame, as the encoder may keep the last.
	if err := e.frame.AllocAudio(n, e.format, e.cfg.SampleRate, ch); err != nil {
		return out, err
	}
	switch {
	case e.planar:
		switch ch {
		case 1:
			p, _ := e.frame.Plane(0)
			copy(unsafe.Slice((*float32)(p), n), samples)
		case 2:
			p0, _ := e.frame.Plane(0)
			p1, _ := e.frame.Plane(1)
			l := unsafe.Slice((*float32)(p0), n)
			r := unsafe.Slice((*float32)(p1), n)
			if n > 0 {
				_ = samples[2*n-1]
				_ = l[n-1]
				_ = r[n-1]
				i := 0
				for ; i+3 < n; i += 4 {
					l[i], r[i] = samples[2*i], samples[2*i+1]
					l[i+1], r[i+1] = samples[2*i+2], samples[2*i+3]
					l[i+2], r[i+2] = samples[2*i+4], samples[2*i+5]
					l[i+3], r[i+3] = samples[2*i+6], samples[2*i+7]
				}
				for ; i < n; i++ {
					l[i] = samples[2*i]
					r[i] = samples[2*i+1]
				}
			}
		default:
			for c := range ch {
				p, _ := e.frame.Plane(c)
				plane := unsafe.Slice((*float32)(p), n)
				for i := range n {
					plane[i] = samples[i*ch+c]
				}
			}
		}
	case e.s16:
		p, _ := e.frame.Plane(0)
		dst := unsafe.Slice((*int16)(p), len(samples))
		if len(samples) > 0 {
			_ = dst[len(samples)-1]
			for i, s := range samples {
				dst[i] = toInt16(s)
			}
		}
	default:
		p, _ := e.frame.Plane(0)
		copy(unsafe.Slice((*float32)(p), len(samples)), samples)
	}
	e.frame.SetPTS(e.pts)
	err := e.enc.Send(e.frame)
	e.frame.Unref()
	if err != nil {
		return out, err
	}
	e.sent = append(e.sent, e.pts)
	e.pts += int64(n)
	for {
		err := e.enc.Receive(e.pkt)
		if ffmpeg.IsAgain(err) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		p := AudioPacket{Data: slices.Clone(e.pkt.Data()), Samples: e.frameSize}
		if len(e.sent) > 0 {
			p.PTS = e.sent[0]
			if len(e.sent) == 1 {
				e.sent = e.sent[:0]
			} else {
				n := copy(e.sent, e.sent[1:])
				e.sent = e.sent[:n]
			}
		}
		e.pkt.Unref()
		out = append(out, p)
	}
}

// Close releases the encoder and its FFmpeg resources, dropping samples
// waiting for a whole frame.
func (e *AudioEncoder) Close() error {
	if e.closed {
		return nil
	}
	e.closed = true
	if e.frame != nil {
		e.frame.Free()
		e.frame = nil
	}
	if e.pkt != nil {
		e.pkt.Free()
		e.pkt = nil
	}
	if e.enc != nil {
		e.enc.Close()
		e.enc = nil
	}
	e.pending = nil
	return nil
}

// AudioDecoderConfig configures a low-latency audio decoder.
type AudioDecoderConfig struct {
	// Codec is the stream codec name; defaults to Opus when empty.
	Codec string
	// SampleRate is the rate in Hz of the samples Decode returns; defaults
	// to 48000, Opus' own, which needs no resampling.
	SampleRate int
	// Channels is 1 (mono) or 2 (stereo) for the samples Decode returns,
	// mixed from the stream's own; defaults to 2.
	Channels int
}

// AudioDecoder decodes Opus packets into interleaved PCM. It is not safe
// for concurrent use.
type AudioDecoder struct {
	cfg    AudioDecoderConfig
	loss   *lossDecoder // libopus, where it decodes instead of FFmpeg
	dec    *ffmpeg.Decoder
	pkt    *ffmpeg.Packet
	frame  *ffmpeg.Frame
	res    *ffmpeg.Resampler
	closed bool
}

// NewAudioDecoder opens a low-latency audio decoder for cfg.
func NewAudioDecoder(cfg AudioDecoderConfig) (*AudioDecoder, error) {
	if cfg.Codec == "" {
		cfg.Codec = Opus
	}
	if cfg.Codec != Opus {
		return nil, fmt.Errorf("codec: unsupported audio codec %q", cfg.Codec)
	}
	if cfg.SampleRate == 0 {
		cfg.SampleRate = 48000
	}
	if cfg.SampleRate < 8000 || cfg.SampleRate > 192000 {
		return nil, fmt.Errorf("codec: sample rate %d must be from 8000 to 192000 Hz", cfg.SampleRate)
	}
	if cfg.Channels == 0 {
		cfg.Channels = 2
	}
	if cfg.Channels != 1 && cfg.Channels != 2 {
		return nil, fmt.Errorf("codec: %d channels must be 1 or 2", cfg.Channels)
	}
	if err := ffmpeg.Load(); err != nil {
		return nil, err
	}
	if slices.Contains(opusRates, cfg.SampleRate) {
		if loss := newLossDecoder(cfg.SampleRate, cfg.Channels); loss != nil {
			return &AudioDecoder{cfg: cfg, loss: loss}, nil
		}
	}
	dec, err := ffmpeg.NewRawAudioDecoder(cfg.Codec, 48000, cfg.Channels)
	if err != nil {
		return nil, err
	}
	d := &AudioDecoder{
		cfg:   cfg,
		dec:   dec,
		pkt:   ffmpeg.NewPacket(),
		frame: ffmpeg.NewFrame(),
		res:   ffmpeg.NewResampler(cfg.SampleRate, cfg.Channels),
	}
	if d.pkt == nil || d.frame == nil {
		d.Close()
		return nil, errors.New("codec: out of memory")
	}
	return d, nil
}

// SampleRate is the rate in Hz of the samples Decode returns.
func (d *AudioDecoder) SampleRate() int { return d.cfg.SampleRate }

// Channels is the channel count of the samples Decode returns.
func (d *AudioDecoder) Channels() int { return d.cfg.Channels }

// Decode decodes one packet and returns its samples, interleaved float32
// at SampleRate, in a new slice; an empty packet returns none. Resampling
// to a rate other than 48000 may hold a few samples back for the next call.
func (d *AudioDecoder) Decode(packet []byte) ([]float32, error) {
	if d.closed {
		return nil, errors.New("codec: audio decoder is closed")
	}
	if len(packet) == 0 {
		return nil, nil
	}
	if d.loss != nil {
		return d.loss.decode(packet, false, 0)
	}
	if err := d.pkt.SetData(packet); err != nil {
		return nil, err
	}
	err := d.dec.Send(d.pkt)
	d.pkt.Unref()
	if err != nil && !ffmpeg.IsAgain(err) {
		return nil, err
	}
	var out []float32
	for {
		err := d.dec.Receive(d.frame)
		if ffmpeg.IsAgain(err) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		samples, err := d.res.Convert(d.frame)
		d.frame.Unref()
		if err != nil {
			return out, err
		}
		out = append(out, samples...)
	}
}

// DecodeLost returns samples samples a channel standing in for a lost
// packet: recovered from next, the packet after it, when next carries FEC,
// else concealed from what came before. Where libopus is not a library
// of its own beside FFmpeg's, nothing is recovered and they are silence.
func (d *AudioDecoder) DecodeLost(next []byte, samples int) ([]float32, error) {
	if d.closed {
		return nil, errors.New("codec: audio decoder is closed")
	}
	if samples <= 0 {
		return nil, nil
	}
	if d.loss == nil {
		return make([]float32, samples*d.cfg.Channels), nil
	}
	return d.loss.decode(next, len(next) > 0, samples)
}

// DecodeInt16 is Decode giving signed 16-bit samples.
func (d *AudioDecoder) DecodeInt16(packet []byte) ([]int16, error) {
	if d.closed {
		return nil, errors.New("codec: audio decoder is closed")
	}
	if len(packet) == 0 {
		return nil, nil
	}
	if d.loss != nil {
		samples, err := d.loss.decode(packet, false, 0)
		if len(samples) == 0 {
			return nil, err
		}
		out := make([]int16, len(samples))
		for i, s := range samples {
			out[i] = toInt16(s)
		}
		return out, err
	}
	if err := d.pkt.SetData(packet); err != nil {
		return nil, err
	}
	err := d.dec.Send(d.pkt)
	d.pkt.Unref()
	if err != nil && !ffmpeg.IsAgain(err) {
		return nil, err
	}
	var out []int16
	for {
		err := d.dec.Receive(d.frame)
		if ffmpeg.IsAgain(err) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		samples, err := d.res.Convert(d.frame)
		d.frame.Unref()
		if err != nil {
			return out, err
		}
		if len(samples) > 0 {
			n := len(samples)
			base := len(out)
			out = slices.Grow(out, n)[:base+n]
			dst := out[base:]
			_ = dst[n-1]
			i := 0
			for ; i+3 < n; i += 4 {
				dst[i] = toInt16(samples[i])
				dst[i+1] = toInt16(samples[i+1])
				dst[i+2] = toInt16(samples[i+2])
				dst[i+3] = toInt16(samples[i+3])
			}
			for ; i < n; i++ {
				dst[i] = toInt16(samples[i])
			}
		}
	}
}

// Reset drops the decoder's state, as before a stream that starts again.
func (d *AudioDecoder) Reset() {
	switch {
	case d.closed:
	case d.loss != nil:
		d.loss.close()
		d.loss = newLossDecoder(d.cfg.SampleRate, d.cfg.Channels)
	default:
		d.dec.Flush()
		d.res.Reset()
	}
}

// Close releases the decoder and its FFmpeg resources.
func (d *AudioDecoder) Close() error {
	if d.closed {
		return nil
	}
	d.closed = true
	if d.loss != nil {
		d.loss.close()
		d.loss = nil
	}
	if d.res != nil {
		d.res.Close()
		d.res = nil
	}
	if d.frame != nil {
		d.frame.Free()
		d.frame = nil
	}
	if d.pkt != nil {
		d.pkt.Free()
		d.pkt = nil
	}
	if d.dec != nil {
		d.dec.Close()
		d.dec = nil
	}
	return nil
}

// toInt16 converts a float32 sample from -1 to 1 to 16 bits, clamping it.
func toInt16(s float32) int16 {
	if s > -1 && s < 1 {
		v := float64(s) * 32767
		return int16(v + math.Copysign(0.5, v))
	}
	if s >= 1 {
		return 32767
	}
	if s <= -1 {
		return -32767
	}
	return 0
}
