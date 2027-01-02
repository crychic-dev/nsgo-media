package mediafile

import (
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// MediaInfo is what Probe reads of a media file.
type MediaInfo struct {
	// Format is the container as FFmpeg's demuxer names it, such as
	// "mov,mp4,m4a,3gp,3g2,mj2" or "matroska,webm".
	Format string
	// Duration is the file's duration, 0 when it gives none.
	Duration time.Duration
	// Bitrate is the file's bit rate in bit/s, all of its tracks
	// together, 0 when it cannot be told.
	Bitrate int64
	// Video is the first video track, the one OpenVideo reads, at its
	// full size; nil when the file has none.
	Video *VideoInfo
	// Audio is the first audio track, the one DecodeAudio decodes; nil
	// when the file has none.
	Audio *AudioInfo
}

// AudioInfo describes an audio track.
type AudioInfo struct {
	// Codec is the codec's FFmpeg name, such as "aac" or "opus".
	Codec string
	// SampleRate and Channels are the track's, as its decoder gives them.
	SampleRate, Channels int
	// Bitrate is the track's bit rate in bit/s, 0 when the file gives
	// none, as Matroska and WebM give none.
	Bitrate int64
	// Duration is the track's duration, or the file's when it gives none
	// of its own.
	Duration time.Duration
}

// Probe reads the container of the media file at path, its duration and
// bit rate, and its first video and audio tracks, without decoding them,
// so a caller can tell whether a file suits it as it is.
func Probe(path string) (MediaInfo, error) {
	if err := ffmpeg.Load(); err != nil {
		return MediaInfo{}, err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return MediaInfo{}, err
	}
	in, err := ffmpeg.Open("file:"+abs, nil, new(atomic.Bool))
	if err != nil {
		return MediaInfo{}, err
	}
	defer in.Close()
	info := MediaInfo{
		Format:   in.Format.FormatName(),
		Duration: max(in.Format.Duration(), 0),
		Bitrate:  max(in.Format.BitRate(), 0),
	}
	video, audio := tracks(in)
	if video != nil {
		v := videoInfo(in, video)
		info.Video = &v
	}
	if audio != nil {
		par := audio.Params()
		info.Audio = &AudioInfo{
			Codec:      par.CodecName(),
			SampleRate: par.SampleRate(),
			Channels:   par.Channels(),
			Bitrate:    max(par.BitRate(), 0),
			Duration:   trackDuration(in, audio),
		}
	}
	return info, nil
}

// tracks are in's first video track, past any attached picture such as a
// cover, and its first audio track, each nil when it has none.
func tracks(in *ffmpeg.Input) (video, audio *ffmpeg.Stream) {
	for _, s := range in.Format.Streams() {
		switch s.Params().Type() {
		case ffmpeg.MediaVideo:
			if video == nil && !s.AttachedPicture() {
				video = s
			}
		case ffmpeg.MediaAudio:
			if audio == nil {
				audio = s
			}
		}
	}
	return video, audio
}

// videoInfo describes in's video track s, its pictures upright at their
// full size.
func videoInfo(in *ffmpeg.Input, s *ffmpeg.Stream) VideoInfo {
	par := s.Params()
	rate := s.AvgFrameRate()
	if rate.Num <= 0 || rate.Den <= 0 {
		rate = s.RealFrameRate()
	}
	if rate.Num <= 0 || rate.Den <= 0 {
		rate = ffmpeg.Rational{}
	}
	info := VideoInfo{
		Codec:    par.CodecName(),
		Width:    par.Width(),
		Height:   par.Height(),
		Rotation: par.Rotation(),
		RateNum:  int(rate.Num),
		RateDen:  int(rate.Den),
		Duration: trackDuration(in, s),
		Alpha:    vp9Alpha(s) || alphaPixelFormat(ffmpeg.PixelFormatName(par.Format())),
		Bitrate:  max(par.BitRate(), 0),
	}
	if info.Rotation == 90 || info.Rotation == 270 {
		info.Width, info.Height = info.Height, info.Width
	}
	return info
}

// trackDuration is s's duration, or in's when s gives none, as a track of
// Matroska gives none.
func trackDuration(in *ffmpeg.Input, s *ffmpeg.Stream) time.Duration {
	if d := s.Duration(); d > 0 {
		return d
	}
	return max(in.Format.Duration(), 0)
}

// vp9Alpha reports a VP9 track with WebM's alpha beside its pictures.
func vp9Alpha(s *ffmpeg.Stream) bool {
	return s.Params().CodecName() == "vp9" && s.Metadata()["alpha_mode"] == "1"
}
