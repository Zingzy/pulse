#ifndef PULSE_VT_ENCODER_DARWIN_H
#define PULSE_VT_ENCODER_DARWIN_H

#include <stdint.h>
#include <stddef.h>

#ifdef __cplusplus
extern "C" {
#endif

#define VT_CODEC_H264 0
#define VT_CODEC_HEVC 1

#define VT_CHROMA_420 0
#define VT_CHROMA_444 1

typedef struct VTEncoderHandle VTEncoderHandle;
typedef struct VTDemoPoolHandle VTDemoPoolHandle;

typedef struct VTEncodedOutput {
    const uint8_t *data;
    int32_t size;
    int32_t is_keyframe;
    uint32_t encode_us;
    int32_t status;
} VTEncodedOutput;

typedef struct VTChroma444ProbeResult {
    int32_t create_status;
    int32_t profile_status;
    int32_t max_delay_status;
    int32_t prepare_status;
    int32_t encode_status;
    int32_t using_hw;
    int32_t sps_profile_idc;
    int32_t sps_chroma_idc;
    char encoder_id[128];
} VTChroma444ProbeResult;

// Lifecycle
VTEncoderHandle *vt_encoder_create(
    int32_t width,
    int32_t height,
    int32_t fps,
    int32_t codec_type,
    int32_t chroma_mode,
    int32_t bitrate_kbps,
    int32_t max_bitrate_kbps,
    int32_t low_latency,
    int32_t *out_status
);

void vt_encoder_destroy(VTEncoderHandle *enc);

int32_t vt_encoder_using_hardware(VTEncoderHandle *enc);
int32_t vt_encoder_codec_type(VTEncoderHandle *enc);
int32_t vt_encoder_chroma_mode(VTEncoderHandle *enc);
int32_t vt_encoder_max_delay_status(VTEncoderHandle *enc);
const char *vt_encoder_id(VTEncoderHandle *enc);

// Live hardware probe for H.264 / HEVC 4:4:4 support (verifies actual emitted SPS chroma_format_idc).
void vt_probe_chroma444(int32_t codec_type, VTChroma444ProbeResult *out);
void vt_probe_chroma444_fmt(int32_t codec_type, uint32_t pixel_format, VTChroma444ProbeResult *out);

// Rewrites an H.264 SPS NALU to set VUI bitstream_restriction_flag=1 and max_num_reorder_frames=0,
// stripping and cleanly re-escaping Annex-B emulation-prevention bytes (0x00 0x00 0x03).
size_t vt_patch_h264_sps_zero_reorder(
    const uint8_t *nalu,
    size_t nalu_len,
    uint8_t *out_nalu,
    size_t out_cap
);

// Live rate / quality updates via VTSessionSetProperty (for voxl FlowController steering).
int32_t vt_encoder_update_rate(
    VTEncoderHandle *enc,
    int32_t bitrate_kbps,
    int32_t max_bitrate_kbps,
    float quality
);

// Zero-copy encode directly from a CVPixelBufferRef (32BGRA or 420f/420v NV12).
// Returns:
//   > 0 : encoded output available in *out (out->data valid until next encode/destroy)
//     0 : frame dropped by encoder (no output)
//   < 0 : OSStatus error (also stored in out->status)
int32_t vt_encoder_encode_pixel_buffer(
    VTEncoderHandle *enc,
    void *cv_pixel_buffer,
    uint64_t pts_us,
    int32_t force_idr,
    VTEncodedOutput *out
);

// Convenience: wrap/copy CPU BGRA bytes into an IOSurface-backed CVPixelBufferRef and encode.
int32_t vt_encoder_encode_bgra(
    VTEncoderHandle *enc,
    const uint8_t *bgra,
    int32_t stride,
    uint64_t pts_us,
    int32_t force_idr,
    VTEncodedOutput *out
);

// CVPixelBuffer helpers for zero-copy ownership transfer.
void vt_pixel_buffer_retain(void *cv_pixel_buffer);
void vt_pixel_buffer_release(void *cv_pixel_buffer);

// Synthetic IOSurface-backed CVPixelBuffer pool for -demo mode and hardware benchmarks.
// is_nv12: 0 = 32BGRA, 1 = 420YpCbCr8BiPlanarFullRange (NV12)
VTDemoPoolHandle *vt_demo_pool_create(int32_t width, int32_t height);
VTDemoPoolHandle *vt_demo_pool_create_fmt(int32_t width, int32_t height, int32_t is_nv12);
void vt_demo_pool_destroy(VTDemoPoolHandle *pool);

// Allocates a pooled IOSurface-backed CVPixelBufferRef, draws an animated desktop-like
// pattern plus a high-contrast 80-bit frame+wall-clock latency barcode in the top-left corner,
// and returns a retained CVPixelBufferRef. Caller must release via vt_pixel_buffer_release().
void *vt_demo_pool_next_frame(
    VTDemoPoolHandle *pool,
    uint64_t frame_idx,
    uint64_t wall_unix_us,
    uint32_t *out_gen_us
);

#ifdef __cplusplus
}
#endif

#endif // PULSE_VT_ENCODER_DARWIN_H
