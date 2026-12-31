#ifndef PULSE_CURSOR_DARWIN_H
#define PULSE_CURSOR_DARWIN_H

#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

#define PULSE_CURSOR_DARWIN_MAX_DIM 128

typedef struct PulseDarwinCursor {
    uint16_t hot_x;
    uint16_t hot_y;
    uint16_t width;
    uint16_t height;
    uint32_t rgba_len;
} PulseDarwinCursor;

// Read-only capture of NSCursor.currentSystemCursor (falling back to arrowCursor if nil).
// Renders NSImage into unpremultiplied RGBA8888 capped cleanly to <= 128x128 and extracts
// exact scaled (hot_x, hot_y). Never hides, moves, or mutates the macOS system cursor.
// Returns:
//   > 0 : bytes written to out_rgba (out->width * out->height * 4)
//     0 : no cursor image available
//    -1 : error or output buffer too small
int32_t pulse_darwin_capture_cursor(
    uint8_t *out_rgba,
    int32_t max_rgba,
    PulseDarwinCursor *out
);

// Off-screen deterministic CoreGraphics test helper: builds an in-memory premultiplied
// CGImage of size (src_w x src_h) filled with (premul_r, premul_g, premul_b, alpha) and
// runs it through the exact same <= 128x128 downscale + unpremultiply + hotspot pipeline.
int32_t pulse_darwin_test_render_synthetic_cursor(
    int32_t src_w,
    int32_t src_h,
    double pt_w,
    double pt_h,
    double hot_x,
    double hot_y,
    uint8_t premul_r,
    uint8_t premul_g,
    uint8_t premul_b,
    uint8_t alpha,
    uint8_t *out_rgba,
    int32_t max_rgba,
    PulseDarwinCursor *out
);

#ifdef __cplusplus
}
#endif

#endif // PULSE_CURSOR_DARWIN_H
