#ifndef PULSE_METAL_PREP_DARWIN_H
#define PULSE_METAL_PREP_DARWIN_H

#include <stdint.h>
#include <stddef.h>

#ifdef __cplusplus
extern "C" {
#endif

#define METAL_DEMO_FMT_BGRA 0
#define METAL_DEMO_FMT_420F 1
#define METAL_DEMO_FMT_444F 2

typedef struct MetalDemoPoolHandle MetalDemoPoolHandle;
typedef struct MetalScalerHandle MetalScalerHandle;

// Returns 1 if an Apple Silicon / Metal GPU device is available for zero-copy compute.
int32_t metal_prep_available(void);
const char *metal_prep_device_name(void);

// Zero-copy Metal GPU compute demo generator writing directly into IOSurface-backed
// CVPixelBuffers (444f bi-planar 4:4:4, 420f bi-planar NV12, or 32BGRA).
MetalDemoPoolHandle *metal_demo_pool_create(int32_t width, int32_t height, int32_t fmt_mode);
void metal_demo_pool_destroy(MetalDemoPoolHandle *pool);

// Renders animated 120 Hz Retina desktop pattern + 80-bit top-left glass-to-glass latency
// barcode + 1px alternating magenta/green chroma test patch on GPU.
// Returns a retained CVPixelBufferRef; caller must release via vt_pixel_buffer_release().
void *metal_demo_pool_next_frame(
    MetalDemoPoolHandle *pool,
    uint64_t frame_idx,
    uint64_t wall_unix_us,
    uint32_t *out_gen_us,
    uint32_t *out_gpu_us
);

// Zero-copy Metal GPU scaler + Rec.709 full-range color-space converter for adaptive motion
// scale and live ScreenCaptureKit (32BGRA/444f/420f -> pooled 444f/420f IOSurface).
MetalScalerHandle *metal_scaler_create(int32_t dst_width, int32_t dst_height, int32_t dst_fmt_mode);
void metal_scaler_destroy(MetalScalerHandle *scaler);

// Scales/converts src_cv_pixel_buffer on Metal GPU into a retained IOSurface CVPixelBufferRef
// at the scaler's target dimensions and format. Caller releases via vt_pixel_buffer_release().
void *metal_scaler_convert(
    MetalScalerHandle *scaler,
    void *src_cv_pixel_buffer,
    uint32_t *out_us
);

// Reads back the top-left 80-bit barcode bytes and 1px magenta/green chroma patch delta
// directly from an IOSurface CVPixelBufferRef (444f, 420f, or 32BGRA) for verification tests.
int32_t metal_inspect_demo_frame(
    void *cv_pixel_buffer,
    uint8_t out_barcode[10],
    int32_t *out_chroma_delta
);

// Returns the CoreVideo OSType pixel format of cv_pixel_buffer (e.g. '444f', 'BGRA', '420f'),
// or 0 if cv_pixel_buffer is NULL.
uint32_t metal_pixel_buffer_format(void *cv_pixel_buffer);

#ifdef __cplusplus
}
#endif

#endif // PULSE_METAL_PREP_DARWIN_H
