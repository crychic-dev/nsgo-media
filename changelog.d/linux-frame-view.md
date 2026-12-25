### Changed

- Draw hardware-decoded pictures on Linux as GTK DMA-BUF textures through `core.FrameView`, instead of a GPU view whose surface GTK read back for every frame. (#0)
