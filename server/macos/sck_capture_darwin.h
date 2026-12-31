#ifndef PULSE_SCK_CAPTURE_DARWIN_H
#define PULSE_SCK_CAPTURE_DARWIN_H

#include <stdint.h>
#include <stddef.h>

#ifdef __cplusplus
extern "C" {
#endif

typedef struct SCKCaptureHandle SCKCaptureHandle;
typedef struct CGInputHandle CGInputHandle;

typedef struct SCKCapturedFrame {
    void *pixel_buffer; // Retained CVPixelBufferRef; caller must release via vt_pixel_buffer_release()
    int32_t width;
    int32_t height;
    uint32_t grab_us;
    float dirty_pct;
    int32_t dirty_rects;
    int32_t has_dirty;
} SCKCapturedFrame;

// Read-only macOS TCC permission checks (never bypasses TCC or triggers unauthorized prompts).
int32_t sck_preflight_screen_capture(void);
int32_t cg_preflight_accessibility(void);

// Queries the main display's native Retina backing pixel dimensions (e.g. 3024x1964).
void sck_main_display_pixel_size(int32_t *out_w, int32_t *out_h);

// ScreenCaptureKit zero-copy capture lifecycle.
// chroma_mode: 0 = 4:2:0 full-range NV12, 1 = 4:4:4 32BGRA.
SCKCaptureHandle *sck_capture_create(
    int32_t width,
    int32_t height,
    int32_t fps,
    int32_t chroma_mode,
    char *err_buf,
    size_t err_buf_len
);

SCKCaptureHandle *sck_capture_create_ex(
    int32_t width,
    int32_t height,
    int32_t fps,
    int32_t chroma_mode,
    int32_t capture_audio,
    char *err_buf,
    size_t err_buf_len
);

SCKCaptureHandle *sck_capture_create_with_options(
    int32_t width,
    int32_t height,
    int32_t fps,
    int32_t chroma_mode,
    int32_t capture_audio,
    int32_t hide_remote_cursor,
    char *err_buf,
    size_t err_buf_len
);

int32_t sck_capture_start(SCKCaptureHandle *cap, char *err_buf, size_t err_buf_len);
void sck_capture_stop(SCKCaptureHandle *cap);
void sck_capture_destroy(SCKCaptureHandle *cap);

int32_t sck_capture_width(SCKCaptureHandle *cap);
int32_t sck_capture_height(SCKCaptureHandle *cap);
int32_t sck_capture_audio_enabled(SCKCaptureHandle *cap);
int32_t sck_capture_shows_cursor(SCKCaptureHandle *cap);

// Waits up to timeout_ms for the latest ScreenCaptureKit CVPixelBufferRef.
// Returns:
//   1 : new frame returned in *out (caller owns retained pixel_buffer)
//   0 : timed out (no new frame / screen idle)
//  -1 : stopped or error
int32_t sck_capture_wait_frame(SCKCaptureHandle *cap, int32_t timeout_ms, SCKCapturedFrame *out);

// Waits up to timeout_ms for the next 20ms (3840-byte) 48kHz stereo Int16 LE PCM audio frame
// captured via ScreenCaptureKit (SCStreamOutputTypeAudio).
// Returns:
//   > 0 : bytes written to out_pcm (3840 for 20ms 48kHz stereo)
//     0 : timed out
//    -1 : stopped or audio disabled
int32_t sck_capture_wait_audio(
    SCKCaptureHandle *cap,
    int32_t timeout_ms,
    uint8_t *out_pcm,
    int32_t out_cap,
    uint64_t *out_ts_us
);

// Converts Float32 stereo/mono samples (interleaved or non-interleaved) into Int16 interleaved
// stereo PCM samples (out_frames * 2 int16 values). Returns number of stereo frames written.
int32_t sck_convert_float32_to_pcm16_interleaved(
    const float *left_or_interleaved,
    const float *right_planar,
    int32_t num_frames,
    int32_t src_channels,
    int32_t non_interleaved,
    int16_t *out_stereo_pcm16
);

// CoreGraphics HID input injection (strictly respects AXIsProcessTrusted()).
CGInputHandle *cg_input_create(void);
void cg_input_destroy(CGInputHandle *inp);
void cg_input_move(CGInputHandle *inp, double nx, double ny);
void cg_input_button(CGInputHandle *inp, uint8_t button, int32_t down, double nx, double ny);
void cg_input_wheel(CGInputHandle *inp, int32_t dx, int32_t dy);
void cg_input_wheel_pixels(CGInputHandle *inp, int32_t has_pos, double nx, double ny, double dx, double dy);
void cg_input_key(CGInputHandle *inp, uint32_t keysym, int32_t down);
void cg_input_paste(CGInputHandle *inp, const char *utf8_text);
void cg_input_release_all(CGInputHandle *inp);

#ifdef __cplusplus
}
#endif

#endif // PULSE_SCK_CAPTURE_DARWIN_H
