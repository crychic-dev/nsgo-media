package mediafile

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// TranscodeConfig is what Transcode writes.
type TranscodeConfig struct {
	// Container is MP4, MOV or WebM; empty takes it from the path's
	// extension, as CreateVideo does.
	Container string
	// Codec is the video codec, one of the container's as CreateVideo
	// takes them; empty is H264, or VP9 in WebM.
	Codec string
	// MaxEdge, when above 0, scales the pictures down until their longer
	// side is at most that many pixels, keeping their aspect ratio;
	// smaller ones keep their size. 0 keeps every picture's size.
	MaxEdge int
	// MaxFrameRate, when above 0, drops a faster source's pictures
	// evenly, keeping one of every two or more, so the rate is at most
	// that many a second; a source at most 5% faster keeps every picture.
	// 0 keeps every picture.
	MaxFrameRate int
	// Bitrate and Quality are the video's, as VideoStream's: a bit rate in
	// bit/s, or when it is 0 a constant quality from 1 (smallest) to 100
	// (best), 0 for 80.
	Bitrate, Quality int
	// Encoder, when not empty, names the FFmpeg video encoder to use, as
	// VideoStream's does.
	Encoder string
	// AudioBitrate is the bit rate in bit/s of audio Transcode encodes; 0
	// is CreateVideo's. Audio already in the container's codec is copied.
	AudioBitrate int
	// Hardware decodes the video on the platform's hardware decoder when
	// it opens, as ReadConfig's does; when the device fails partway, the
	// file is written again from the start in software.
	Hardware bool
	// Progress, when not nil, is called on Transcode's goroutine after
	// each picture is encoded, with the picture's time and the source's
	// duration, 0 when the file gives none.
	Progress func(done, total time.Duration)
}

// Transcode writes the video file at src into a file at dst encoded again
// as cfg asks, such as H.264 with AAC in MP4, which every player plays.
//
// The first video track, past any cover's picture, is decoded, scaled and
// encoded again, HDR tone-mapped to SDR as OpenVideo's pictures are, and
// keeps the turn the source asks for. The first audio track is copied when
// it is already the container's codec, AAC in MP4 and MOV and Opus in WebM,
// and otherwise encoded into it with at most two channels. Pictures keep
// their times from the start of the earlier of the two tracks. Nothing else
// of the source is kept: no other track, no chapter and no metadata, such
// as where it was recorded.
//
// Like CreateVideo, Transcode writes beside dst under a temporary name and
// moves the file to dst only when it is finished, so a failure or ctx
// ending leaves nothing at dst; dst may be src. When ctx ends, Transcode
// returns its error.
func Transcode(ctx context.Context, src, dst string, cfg TranscodeConfig) error {
	container, err := containerOf(dst, cfg.Container)
	if err != nil {
		return err
	}
	if cfg.Codec == "" {
		cfg.Codec = H264
		if container == WebM {
			cfg.Codec = VP9
		}
	}
	if !slices.Contains(containerCodecs[container], cfg.Codec) {
		return fmt.Errorf("mediafile: %s does not take %q video; it takes %s", container, cfg.Codec, strings.Join(containerCodecs[container], ", "))
	}
	if cfg.MaxEdge < 0 || cfg.MaxFrameRate < 0 || cfg.AudioBitrate < 0 {
		return fmt.Errorf("mediafile: a longest side of %d, a frame rate of %d and an audio bit rate of %d must not be negative", cfg.MaxEdge, cfg.MaxFrameRate, cfg.AudioBitrate)
	}
	if err := ffmpeg.Load(); err != nil {
		return err
	}
	srcAbs, err := filepath.Abs(src)
	if err != nil {
		return err
	}
	abs, tmp, err := createTemp(dst)
	if err != nil {
		return err
	}
	t := &transcoder{cfg: cfg, container: container}
	err = t.run(ctx, srcAbs, tmp, cfg.Hardware)
	if err != nil && t.onHardware && ctx.Err() == nil {
		// A device that fails may have failed any picture, so the file
		// starts again, in software.
		err = t.run(ctx, srcAbs, tmp, false)
	}
	return moveDone(tmp, abs, err)
}

// transcoder holds what one pass of Transcode writes with.
type transcoder struct {
	cfg        TranscodeConfig
	container  string
	onHardware bool // the last pass decoded the video on hardware

	in           *ffmpeg.Input
	mux          *ffmpeg.Muxer
	pkt          *ffmpeg.Packet
	video, audio *ffmpeg.Stream
	zero         time.Duration // the source's time that becomes the file's 0
	total        time.Duration

	dec        *ffmpeg.Decoder
	frame, sw  *ffmpeg.Frame // a decoded picture, and a hardware one's copy in memory
	track      *videoTrack
	every      int // the pictures of which one is kept
	seen       int // the pictures from the start decoded so far
	lastPTS    int64
	toneMap    ffmpeg.Scaler // HDR pictures into the track's RGBA
	rgba       unsafe.Pointer
	rgbaStride int

	copyAudio int // the stream audio is copied into, -1 when it is encoded or absent
	adec      *ffmpeg.Decoder
	aframe    *ffmpeg.Frame
	atrack    *audioTrack
	resampler *ffmpeg.Resampler
	aStarted  bool
	aSkip     int // samples still to drop from the audio's start
}

// run writes the file tmp from src, decoding on hardware when hardware is
// set and the device opens.
func (t *transcoder) run(ctx context.Context, src, tmp string, hardware bool) (err error) {
	defer t.release()
	*t = transcoder{cfg: t.cfg, container: t.container, copyAudio: -1, lastPTS: ffmpeg.NoPTS}
	interrupt := new(atomic.Bool)
	stop := context.AfterFunc(ctx, func() { interrupt.Store(true) })
	defer stop()
	defer func() {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
	}()
	if t.in, err = ffmpeg.Open("file:"+src, nil, interrupt); err != nil {
		return err
	}
	t.video, t.audio = tracks(t.in)
	if t.video == nil {
		return errors.New("mediafile: the file has no video track")
	}
	if t.audio != nil && (t.audio.Params().SampleRate() <= 0 || t.audio.Params().Channels() < 1) {
		t.audio = nil
	}
	for _, s := range t.in.Format.Streams() {
		if s != t.video && s != t.audio {
			s.SetDiscard(ffmpeg.DiscardAll)
		}
	}
	t.zero = startOf(t.video)
	if t.audio != nil {
		t.zero = min(t.zero, startOf(t.audio))
	}
	t.total = trackDuration(t.in, t.video)
	if t.dec, err = newVideoDecoder(t.video, hardware && hardwareDecodes(t.video)); err != nil {
		return err
	}
	t.onHardware = t.dec.HWDevice != ""
	t.pkt, t.frame, t.sw = ffmpeg.NewPacket(), ffmpeg.NewFrame(), ffmpeg.NewFrame()
	if t.pkt == nil || t.frame == nil || t.sw == nil {
		return errors.New("mediafile: out of memory")
	}
	if t.mux, err = ffmpeg.NewMuxer("file:"+tmp, t.container); err != nil {
		return err
	}
	if err := t.openVideo(); err != nil {
		return err
	}
	if t.audio != nil {
		if err := t.openAudio(); err != nil {
			return err
		}
	}
	var opts map[string]string
	if t.container == MP4 {
		opts = map[string]string{"movflags": "+faststart"}
	}
	if err := t.mux.Start(opts); err != nil {
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := t.in.Format.ReadPacket(t.pkt)
		if ffmpeg.IsEOF(err) {
			break
		}
		if err != nil {
			return err
		}
		if i := t.pkt.StreamIndex(); i == t.video.Index() {
			err = t.decodeVideo(t.pkt)
		} else if t.audio != nil && i == t.audio.Index() {
			err = t.writeAudio(t.pkt)
		}
		t.pkt.Unref()
		if err != nil {
			return err
		}
	}
	if err := t.decodeVideo(nil); err != nil {
		return err
	}
	if t.track.last < 0 {
		return errors.New("mediafile: no picture of the video decoded")
	}
	if err := t.track.flush(t.mux); err != nil {
		return err
	}
	if t.audio != nil {
		if err := t.writeAudio(nil); err != nil {
			return err
		}
	}
	if err := t.mux.Finish(); err != nil {
		return err
	}
	err = t.mux.Close()
	t.mux = nil
	return err
}

// startOf is s's first time, 0 when it gives none.
func startOf(s *ffmpeg.Stream) time.Duration {
	if st := s.StartTime(); st != ffmpeg.NoPTS {
		return s.TimeBase().Duration(st)
	}
	return 0
}

// openVideo adds the video track: the source's pictures fitted within
// MaxEdge as they show with square pixels, at its rate divided so it is at
// most MaxFrameRate, turned as the source asks.
func (t *transcoder) openVideo() error {
	par := t.video.Params()
	w, h := fitEdge(par.Width(), par.Height(), par.SampleAspectRatio(), t.cfg.MaxEdge)
	rate := t.video.AvgFrameRate()
	if rate.Num <= 0 || rate.Den <= 0 {
		rate = t.video.RealFrameRate()
	}
	t.every = 1
	switch {
	case rate.Num <= 0 || rate.Den <= 0:
		// A rate for the encoder to aim its bit rate and keyframes at.
		rate = ffmpeg.Rational{Num: 30, Den: 1}
		if t.cfg.MaxFrameRate > 0 {
			rate.Num = int32(t.cfg.MaxFrameRate)
		}
	case t.cfg.MaxFrameRate > 0:
		t.every = max(1, int(math.Ceil(rate.Float()/float64(t.cfg.MaxFrameRate)-0.05)))
		rate.Den *= int32(t.every)
	}
	v := VideoStream{
		Codec: t.cfg.Codec, Width: w, Height: h, RateNum: int(rate.Num), RateDen: int(rate.Den),
		Bitrate: t.cfg.Bitrate, Quality: t.cfg.Quality, Encoder: t.cfg.Encoder,
	}
	if err := checkVideo(t.container, v); err != nil {
		return err
	}
	var err error
	if t.track, err = newVideoTrack(t.mux, v); err != nil {
		return err
	}
	if rot := par.Rotation(); rot != 0 {
		return t.mux.SetRotation(t.track.stream, rot)
	}
	return nil
}

// fitEdge is the even size that a w×h picture, its pixels sar as wide as
// tall, shows at with square pixels, its longer side no more than edge when
// edge is above 0 and never enlarged.
func fitEdge(w, h int, sar ffmpeg.Rational, edge int) (int, int) {
	fw, fh := float64(w), float64(h)
	if sar.Num > 0 && sar.Den > 0 {
		fw *= sar.Float()
	}
	if long := max(fw, fh); edge > 0 && long > float64(edge) {
		fw, fh = fw*float64(edge)/long, fh*float64(edge)/long
	}
	// The nudge keeps a side that divides exactly from rounding down past it.
	even := func(v float64) int { return max(2, int(v+1e-6)&^1) }
	return even(fw), even(fh)
}

// decodeVideo decodes pkt, nil draining the decoder, and encodes the
// pictures it gives.
func (t *transcoder) decodeVideo(pkt *ffmpeg.Packet) error {
	for {
		err := t.dec.Send(pkt)
		if !ffmpeg.IsAgain(err) {
			// A damaged packet is skipped, as a player skips it.
			if err != nil && !ffmpeg.IsEOF(err) && !errors.Is(err, ffmpeg.ErrInvalidData) {
				return err
			}
			break
		}
		// The decoder gives out pictures before it takes more.
		if err := t.receiveVideo(); err != nil {
			return err
		}
	}
	return t.receiveVideo()
}

func (t *transcoder) receiveVideo() error {
	for {
		err := t.dec.Receive(t.frame)
		if ffmpeg.IsAgain(err) || ffmpeg.IsEOF(err) {
			return nil
		}
		if err != nil {
			return err
		}
		err = t.encodePicture(t.frame)
		t.frame.Unref()
		if err != nil {
			return err
		}
	}
}

// encodePicture encodes f when it shows from the file's start and is one
// of those the rate keeps.
func (t *transcoder) encodePicture(f *ffmpeg.Frame) error {
	pts := f.BestEffortTimestamp()
	if pts == ffmpeg.NoPTS {
		pts = 0
		if t.lastPTS != ffmpeg.NoPTS {
			pts = t.lastPTS + max(f.DurationTS(), 1)
		}
	}
	t.lastPTS = pts
	at := t.video.TimeBase().Duration(pts) - t.zero
	if at < 0 {
		// A picture an edit list hides, before the file's start.
		return nil
	}
	t.seen++
	if (t.seen-1)%t.every != 0 {
		return nil
	}
	out, err := t.track.at(at)
	if err != nil {
		// Its time rounds onto the last picture's.
		return nil
	}
	src := f
	if f.Hardware() {
		t.sw.Unref()
		if err := f.TransferTo(t.sw); err != nil {
			return fmt.Errorf("mediafile: copy a hardware picture: %w", err)
		}
		if err := t.sw.CopyProps(f); err != nil {
			return err
		}
		src = t.sw
	}
	src.AssumeColorSpace()
	if src.HDR() {
		if err := t.toneMapped(src); err != nil {
			return err
		}
		src = t.track.src
	}
	err = t.track.encode(t.mux, src, out)
	if src == t.track.src {
		src.SetPlane(0, nil, 0)
	}
	if err != nil {
		return err
	}
	if t.cfg.Progress != nil {
		t.cfg.Progress(at, t.total)
	}
	return nil
}

// toneMapped tone-maps the HDR picture f to SDR RGBA at the track's size,
// as OpenVideo's pictures are, into the track's RGBA frame.
func (t *transcoder) toneMapped(f *ffmpeg.Frame) error {
	w, h := t.track.w, t.track.h
	if t.rgba == nil {
		if t.rgba = ffmpeg.Alloc(w * h * 4); t.rgba == nil {
			return errors.New("mediafile: out of memory")
		}
		t.rgbaStride = w * 4
	}
	if err := t.toneMap.Scale(f, t.rgba, t.rgbaStride, w, h); err != nil {
		return err
	}
	t.track.src.SetGeometry(w, h, t.track.formats[RGBA])
	t.track.src.SetPlane(0, t.rgba, t.rgbaStride)
	return nil
}

// openAudio adds the audio track: a copy of the source's when it is the
// container's codec, else the source's encoded with at most two channels.
func (t *transcoder) openAudio() error {
	par := t.audio.Params()
	want := "aac"
	if t.container == WebM {
		want = "opus"
	}
	if par.CodecName() == want {
		// Codec tags of MP4 and MOV hold in either.
		keepTag := t.container != WebM && strings.HasPrefix(t.in.Format.FormatName(), "mov")
		var err error
		t.copyAudio, err = t.mux.AddCopy(par, t.audio.TimeBase(), keepTag)
		return err
	}
	var err error
	if t.adec, err = ffmpeg.NewDecoder(par, t.audio.TimeBase(), 0, "", 0); err != nil {
		return err
	}
	channels := min(par.Channels(), 2)
	if t.atrack, err = newAudioTrack(t.mux, t.container, AudioStream{SampleRate: par.SampleRate(), Channels: channels, Bitrate: t.cfg.AudioBitrate}); err != nil {
		return err
	}
	t.resampler = ffmpeg.NewResampler(par.SampleRate(), channels)
	if t.aframe = ffmpeg.NewFrame(); t.aframe == nil {
		return errors.New("mediafile: out of memory")
	}
	return nil
}

// writeAudio copies pkt or decodes and encodes it, nil finishing the track.
func (t *transcoder) writeAudio(pkt *ffmpeg.Packet) error {
	if t.copyAudio >= 0 {
		if pkt == nil {
			return nil
		}
		shift := t.audio.TimeBase().Units(t.zero)
		pts, dts := pkt.PTS(), pkt.DTS()
		if pts != ffmpeg.NoPTS {
			pts -= shift
		}
		if dts != ffmpeg.NoPTS {
			dts -= shift
		}
		pkt.SetTimestamps(pts, dts)
		return t.mux.Write(t.copyAudio, pkt)
	}
	for {
		err := t.adec.Send(pkt)
		if !ffmpeg.IsAgain(err) {
			if err != nil && !ffmpeg.IsEOF(err) && !errors.Is(err, ffmpeg.ErrInvalidData) {
				return err
			}
			break
		}
		if err := t.receiveAudio(); err != nil {
			return err
		}
	}
	if err := t.receiveAudio(); err != nil {
		return err
	}
	if pkt != nil {
		return nil
	}
	rest, err := t.resampler.Flush()
	if err != nil {
		return err
	}
	return t.atrack.write(t.mux, rest, true)
}

func (t *transcoder) receiveAudio() error {
	for {
		err := t.adec.Receive(t.aframe)
		if ffmpeg.IsAgain(err) || ffmpeg.IsEOF(err) {
			return nil
		}
		if err != nil {
			return err
		}
		err = t.encodeSamples(t.aframe)
		t.aframe.Unref()
		if err != nil {
			return err
		}
	}
}

// encodeSamples encodes f's samples, the first from the file's start:
// silence before audio that starts late, and none of what comes before
// the start.
func (t *transcoder) encodeSamples(f *ffmpeg.Frame) error {
	channels := t.atrack.channels
	if !t.aStarted {
		t.aStarted = true
		if pts := f.BestEffortTimestamp(); pts != ffmpeg.NoPTS {
			at := t.audio.TimeBase().Duration(pts) - t.zero
			n := int(math.Round(at.Seconds() * float64(t.audio.Params().SampleRate())))
			if n > 0 {
				if err := t.atrack.write(t.mux, make([]float32, n*channels), false); err != nil {
					return err
				}
			} else {
				t.aSkip = -n
			}
		}
	}
	samples, err := t.resampler.Convert(f)
	if err != nil {
		return err
	}
	if t.aSkip > 0 {
		drop := min(t.aSkip, len(samples)/channels)
		t.aSkip -= drop
		samples = samples[drop*channels:]
	}
	return t.atrack.write(t.mux, samples, false)
}

// release frees what the last pass holds.
func (t *transcoder) release() {
	if t.track != nil {
		t.track.close()
	}
	if t.atrack != nil {
		t.atrack.close()
	}
	if t.mux != nil {
		t.mux.Close()
	}
	for _, d := range []*ffmpeg.Decoder{t.dec, t.adec} {
		if d != nil {
			d.Close()
		}
	}
	if t.resampler != nil {
		t.resampler.Close()
	}
	for _, f := range []*ffmpeg.Frame{t.frame, t.sw, t.aframe} {
		if f != nil {
			f.Free()
		}
	}
	if t.pkt != nil {
		t.pkt.Free()
	}
	t.toneMap.Close()
	if t.rgba != nil {
		ffmpeg.Free(t.rgba)
	}
	if t.in != nil {
		t.in.Close()
	}
}
