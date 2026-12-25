package player

import (
	"testing"

	"github.com/nsgo-dev/nsgo/core"

	"github.com/nsgo-dev/nsgo-media/internal/pipeline"
)

func TestDMABufFrameDescribesTheExportedPlanes(t *testing.T) {
	released := 0
	pic := &pipeline.GPUPicture{
		Kind: pipeline.GPUDMABuf, Width: 1920, Height: 1080, Deep: true,
		ColorSpace: avColorSpaceSMPTE170M, FullRange: true, Rotation: 90,
		Planes: [2]pipeline.GPUPlane{
			{FD: 7, Offset: 0, Pitch: 4096, FourCC: 0x20363152, Modifier: 0x0200000018601b04},
			{FD: 8, Offset: 64, Pitch: 4096, FourCC: 0x32335247, Modifier: 0x0200000018601b04},
		},
	}
	f := dmabufFrame(pic, func() { released++ })
	if f.Width != 1920 || f.Height != 1080 || f.FourCC != drmFormatP010 || f.Modifier != 0x0200000018601b04 ||
		f.Matrix != core.YUVMatrixBT601 || !f.FullRange || f.Rotation != 90 {
		t.Fatalf("frame %+v", f)
	}
	if len(f.Planes) != 2 || f.Planes[1] != (core.DMABufFramePlane{FD: 8, Offset: 64, Stride: 4096}) {
		t.Fatalf("planes %+v", f.Planes)
	}
	f.Release()
	if released != 1 {
		t.Fatalf("released %d times", released)
	}
	pic.Deep, pic.ColorSpace = false, 1
	if f := dmabufFrame(pic, nil); f.FourCC != drmFormatNV12 || f.Matrix != core.YUVMatrixBT709 {
		t.Fatalf("8-bit BT.709 frame %+v", f)
	}
}
