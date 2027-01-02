# Media files

How `mediafile` writes, trims, transcodes and reads video and audio files for other NSGo modules. Read this before changing its encoders, its muxing, its timestamps or how it seeks.

## Writing

`CreateVideo` and `CreateAudio` write beside their path under a temporary name, so a file appears at the path only when it is finished.

- `Close` drains the encoders, writes the trailer and renames the file to the path. `Abort` removes it, and so does `Close` after a failed write.
- `ClosePartial` after a failed write still drains, writes the trailer and renames the file when the muxer holds a video packet, so a recorder keeps the frames written before the failure.

The video encoder is the first of the platform's to open, hardware first, then `prores_ks` for ProRes or `libvpx-vp9`. It is tuned for a file, not for latency: B-frames where every device of the encoder takes them, a 2 s keyframe interval, and a constant quality where it has one. `Encoders` opens each encoder the same way at a small size, once a process, so its list is exactly what `CreateVideo` would open.

- Images convert in Go to the alpha the encoder takes (premultiplied over black without alpha, straight with it), and through swscale to its pixel format in BT.709's limited range.
- `WriteFrame`'s BGRA, BGRX, RGBA and NV12 rows go to swscale in place at their stride, converted in Go only to unpremultiply for a track with alpha.
- Video timestamps count in the finest unit not finer than 1/90000 s of which a frame at the stream's rate is a whole number. `WriteVideo` puts each frame one frame after the last; `WriteVideoAt` at its own time rounded to the unit.
- Audio is resampled where the codec takes no such rate, cut into the encoder's frames and interleaved by FFmpeg's muxer. MP4 and M4A move their index to the front.
- HEVC is tagged `hvc1` for Apple's players, except from VAAPI, whose drivers may write parameter sets of their own, which `hev1` keeps in the stream.

## Trimming

`Trim` copies packets without decoding, writing under a temporary name as `CreateVideo` does.

1. A first pass seeks to the keyframe at or before the start, going back further while the first picture after the seek starts later, and finds the picture showing at the start, which becomes time 0.
2. Earlier pictures get negative timestamps, which FFmpeg's MOV muxer hides with its edit list, so players start on the picture showing at the start.
3. The copy writes the first video track and every audio track, the audio from the packet before the span, which its decoder needs.
4. A video packet at or after the end that a packet of the span refers to is written at the end with no duration and marked to discard, so the edit list ends exactly there. The packets crossing the end are shortened to it.

The video track keeps its time base as its timescale, and the codec parameters and rotation are copied unchanged.

## Transcoding

`Transcode` reads the source once, decodes its first video track and encodes it again through the track `CreateVideo` writes with, so it opens the same encoders, hardware first, and writes under a temporary name as `CreateVideo` does.

- Each picture is scaled and converted into the encoder's format in one swscale pass, its color space tagged as the reader tags untagged ones. An HDR picture goes through the reader's tone mapping to RGBA first, so the file shows what `OpenVideo` shows.
- The size is the picture's with square pixels, its longer side fitted within `MaxEdge` and rounded down to even sizes. The rotation goes into the display matrix with the translation a camera writes, so players that place the picture by the matrix show it whole.
- `MaxFrameRate` keeps one of every n pictures, n from the average rate, so a constant-rate source keeps an even cadence. Pictures keep their times from the start of the earlier of the video and audio tracks; a picture before it, which an edit list hides, is dropped.
- AAC into MP4 or MOV and Opus into WebM is copied. Other audio is decoded, mixed down to at most two channels and encoded, with silence before a track that starts late and its samples before the start dropped.
- Hardware decoding copies each picture into memory, as the reader does, which can cost more than it saves: 10 s of 1080p60 H.264 into 720p30 took 1.8 s decoded on VAAPI and 1.0 s in software, both encoded on VAAPI (Ryzen 7 5800H, 2027-01-02). A device that fails partway starts the file again in software, as the pictures already encoded cannot be taken back.
- The context's end stops the demuxer's reads through its interrupt, and the pass checks it before each packet.

## Reading

`OpenVideo` demuxes only the first video track and decodes on its caller's goroutine, one call at a time, so it needs no window and runs from any goroutine.

- `Frame` at a time is the last picture starting at or before it. It decodes on for a short distance ahead, and otherwise seeks to the keyframe at or before the time, seeking further back while B-frames make the first picture start later.
- Every way of reaching a picture gives the same pixels. Hardware decoding, only on request, copies each picture into memory, where MediaCodec already gives it, and repacks NV12 and P010 into software's planar format, so swscale's conversion is the same; a failing device gives way to software for good.
- VP9's alpha, which WebM keeps beside each packet, decodes in a second decoder whose luma becomes the alpha plane.
- Pictures convert to straight upright RGBA, tone-mapping HDR as the player does, scaled in the same conversion when a maximum width is asked for.
- `Next` decodes on from the last picture returned, so it visits each once in presentation order.
- `Probe` opens a file as `OpenVideo` does and decodes nothing. Its first video track, past a cover's picture, is the one `OpenVideo` reads, and its first audio track the one `DecodeAudio` decodes. A Matroska or WebM track gives no bit rate, and the file's duration stands in for the track's.
