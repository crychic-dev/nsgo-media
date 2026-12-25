package player

import (
	"github.com/nsgo-dev/nsgo/core"

	"github.com/nsgo-dev/nsgo-media/internal/pipeline"
)

// DRM formats of the two-plane pictures hardware decoders export.
const (
	drmFormatNV12 uint32 = 0x3231564e // 'NV12'
	drmFormatP010 uint32 = 0x30313050 // 'P010'
)

// AVColorSpace values of the BT.601 matrices.
const (
	avColorSpaceBT470BG   = 5
	avColorSpaceSMPTE170M = 6
)

// framePicture is a view drawing DMA-BUF pictures as the toolkit's own
// textures (core.FrameView, Linux with GTK 4.16), where a GPU view's
// surface would be read back for every frame the window composites.
type framePicture struct {
	p     *Player
	sink  *core.FrameSink
	shown *pipeline.Frame
}

// frameTarget reports whether views draw DMA-BUF pictures through a
// core.FrameView.
func frameTarget() bool { return core.SupportsDMABufFrames() }

// draw shows f, the frame showing, when it is a DMA-BUF picture, holding
// it until the toolkit no longer draws it. Any other frame clears the
// view, under the image view that shows pictures in memory.
func (fp *framePicture) draw(f *pipeline.Frame) {
	if f == nil || f.GPU == nil || f.GPU.Kind != pipeline.GPUDMABuf {
		if fp.shown != nil {
			fp.sink.Clear()
			fp.shown = nil
		}
		return
	}
	if f == fp.shown {
		return
	}
	fp.shown = f
	fp.sink.Show(dmabufFrame(f.GPU, fp.p.pl.Hold(f)))
}

// drop takes the picture away.
func (fp *framePicture) drop() {
	if fp.shown != nil {
		fp.sink.Clear()
		fp.shown = nil
	}
}

// dmabufFrame describes pic, exported a layer a plane, as one two-plane
// frame, which release gives back.
func dmabufFrame(pic *pipeline.GPUPicture, release func()) *core.DMABufFrame {
	fourcc := drmFormatNV12
	if pic.Deep {
		fourcc = drmFormatP010
	}
	matrix := core.YUVMatrixBT709
	if pic.ColorSpace == avColorSpaceBT470BG || pic.ColorSpace == avColorSpaceSMPTE170M {
		matrix = core.YUVMatrixBT601
	}
	planes := make([]core.DMABufFramePlane, len(pic.Planes))
	for i, pl := range pic.Planes {
		planes[i] = core.DMABufFramePlane{FD: pl.FD, Offset: pl.Offset, Stride: pl.Pitch}
	}
	return &core.DMABufFrame{
		Width:     pic.Width,
		Height:    pic.Height,
		FourCC:    fourcc,
		Modifier:  pic.Planes[0].Modifier,
		Planes:    planes,
		Matrix:    matrix,
		FullRange: pic.FullRange,
		Rotation:  pic.Rotation,
		Release:   release,
	}
}
