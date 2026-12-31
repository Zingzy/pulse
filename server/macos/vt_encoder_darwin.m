#import <Foundation/Foundation.h>
#import <VideoToolbox/VideoToolbox.h>
#import <CoreMedia/CoreMedia.h>
#import <CoreVideo/CoreVideo.h>
#import <CoreFoundation/CoreFoundation.h>

#include <pthread.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

#include "vt_encoder_darwin.h"

static inline uint64_t monotonic_now_ns(void) {
    return clock_gettime_nsec_np(CLOCK_UPTIME_RAW);
}

typedef struct VTFrameCallbackCtx {
    VTEncoderHandle *enc;
    OSStatus status;
    int32_t dropped;
    int32_t has_output;
    int32_t is_keyframe;
    int32_t out_size;
    uint64_t done_ns;
} VTFrameCallbackCtx;

struct VTEncoderHandle {
    pthread_mutex_t mu;
    VTCompressionSessionRef session;
    CVPixelBufferPoolRef bgra_pool;
    dispatch_semaphore_t frame_sem;
    VTFrameCallbackCtx active_ctx;
    int32_t width;
    int32_t height;
    int32_t fps;
    int32_t codec_type;
    int32_t chroma_mode;
    int32_t bitrate_kbps;
    int32_t max_bitrate_kbps;
    int32_t low_latency;
    int32_t using_hw;
    int32_t max_delay_status;
    char encoder_id[128];
    uint64_t frame_count;

    // Reusable Annex-B output buffer (grown with realloc, zero per-frame malloc).
    uint8_t *out_buf;
    size_t out_cap;
    size_t out_len;

    // Scratch buffer used only if CMBlockBuffer is non-contiguous.
    uint8_t *scratch_buf;
    size_t scratch_cap;
};

struct VTDemoPoolHandle {
    CVPixelBufferPoolRef pool;
    int32_t width;
    int32_t height;
    int32_t is_nv12;
    uint32_t *base_bgra; // precomputed static background row pattern (32BGRA mode)
    uint8_t *base_y;     // precomputed static luma plane (420f NV12 mode)
    uint8_t *base_uv;    // precomputed static chroma plane (420f NV12 mode)
};

// ============================================================================
// SPS Exp-Golomb Parser (for real 4:4:4 chroma_format_idc verification)
// ============================================================================

typedef struct {
    const uint8_t *buf;
    size_t len;
    size_t bit_pos;
} VTBitReader;

static uint32_t vt_br_bits(VTBitReader *br, int n) {
    uint32_t v = 0;
    for (int i = 0; i < n; i++) {
        size_t byte_i = br->bit_pos >> 3;
        int bit_i = 7 - (int)(br->bit_pos & 7);
        uint32_t b = (byte_i < br->len) ? ((br->buf[byte_i] >> bit_i) & 1u) : 0u;
        v = (v << 1) | b;
        br->bit_pos++;
    }
    return v;
}

static uint32_t vt_br_ue(VTBitReader *br) {
    int zeros = 0;
    while (br->bit_pos < br->len * 8 && vt_br_bits(br, 1) == 0 && zeros < 31) {
        zeros++;
    }
    if (zeros == 0) return 0;
    return ((1u << zeros) - 1u) + vt_br_bits(br, zeros);
}

static size_t vt_strip_epb(const uint8_t *src, size_t src_len, uint8_t *dst, size_t dst_cap) {
    size_t out = 0;
    for (size_t i = 0; i < src_len && out < dst_cap; i++) {
        if (i + 2 < src_len && src[i] == 0 && src[i + 1] == 0 && src[i + 2] == 3) {
            dst[out++] = 0;
            if (out < dst_cap) dst[out++] = 0;
            i += 2;
        } else {
            dst[out++] = src[i];
        }
    }
    return out;
}

static size_t vt_add_epb(const uint8_t *rbsp, size_t rlen, uint8_t *dst, size_t dst_cap) {
    size_t out = 0;
    int zeros = 0;
    for (size_t i = 0; i < rlen; i++) {
        uint8_t b = rbsp[i];
        if (zeros >= 2 && b <= 3) {
            if (out >= dst_cap) return 0;
            dst[out++] = 0x03;
            zeros = 0;
        }
        if (out >= dst_cap) return 0;
        dst[out++] = b;
        zeros = (b == 0) ? (zeros + 1) : 0;
    }
    return out;
}

typedef struct {
    uint8_t *buf;
    size_t cap_bytes;
    size_t bit_pos;
    int overflow;
} VTBitWriter;

static void vt_bw_bit(VTBitWriter *bw, uint32_t bit) {
    size_t byte_i = bw->bit_pos >> 3;
    if (byte_i >= bw->cap_bytes) {
        bw->overflow = 1;
        return;
    }
    int shift = 7 - (int)(bw->bit_pos & 7);
    if ((bw->bit_pos & 7) == 0) {
        bw->buf[byte_i] = 0;
    }
    if (bit & 1u) {
        bw->buf[byte_i] |= (uint8_t)(1u << shift);
    }
    bw->bit_pos++;
}

static void vt_bw_bits(VTBitWriter *bw, uint32_t val, int n) {
    for (int i = n - 1; i >= 0; i--) {
        vt_bw_bit(bw, (val >> i) & 1u);
    }
}

static void vt_bw_ue(VTBitWriter *bw, uint32_t val) {
    uint32_t v = val + 1;
    int bits = 0;
    uint32_t tmp = v;
    while (tmp > 0) {
        bits++;
        tmp >>= 1;
    }
    for (int i = 0; i < bits - 1; i++) {
        vt_bw_bit(bw, 0);
    }
    vt_bw_bits(bw, v, bits);
}

static int32_t vt_br_se(VTBitReader *br) {
    uint32_t v = vt_br_ue(br);
    return (v & 1u) ? (int32_t)((v + 1u) >> 1) : -(int32_t)(v >> 1);
}

// Rewrites an H.264 SPS NALU emitted by Apple VideoToolbox (which omits VUI bitstream_restriction_flag
// even when AllowFrameReordering=false) to set bitstream_restriction_flag=1 and max_num_reorder_frames=0.
// This eliminates Chrome/VideoToolbox hardware decoder's 4-to-16 frame DPB reorder delay (~67-133ms -> ~1.5ms).
size_t vt_patch_h264_sps_zero_reorder(
    const uint8_t *nalu,
    size_t nalu_len,
    uint8_t *out_nalu,
    size_t out_cap
) {
    if (!nalu || nalu_len < 6 || (nalu[0] & 0x1fu) != 7 || out_cap < nalu_len + 16) {
        return 0;
    }
    uint8_t rbsp[256];
    if (nalu_len - 1 > sizeof(rbsp)) {
        return 0;
    }
    size_t rlen = vt_strip_epb(nalu + 1, nalu_len - 1, rbsp, sizeof(rbsp));
    VTBitReader br = { rbsp, rlen, 0 };
    size_t total_bits = rlen * 8;

    uint32_t prof = vt_br_bits(&br, 8);
    (void)vt_br_bits(&br, 8); // constraint flags
    (void)vt_br_bits(&br, 8); // level_idc
    (void)vt_br_ue(&br);      // seq_parameter_set_id

    if (prof == 100 || prof == 110 || prof == 122 || prof == 244 ||
        prof == 44 || prof == 83 || prof == 86 || prof == 118 ||
        prof == 128 || prof == 138 || prof == 139 || prof == 134) {
        uint32_t chroma = vt_br_ue(&br);
        if (chroma == 3) {
            (void)vt_br_bits(&br, 1); // separate_colour_plane_flag
        }
        (void)vt_br_ue(&br);      // bit_depth_luma_minus8
        (void)vt_br_ue(&br);      // bit_depth_chroma_minus8
        (void)vt_br_bits(&br, 1); // qpprime_y_zero_transform_bypass_flag
        if (vt_br_bits(&br, 1)) { // seq_scaling_matrix_present_flag
            int cnt = (chroma == 3) ? 12 : 8;
            for (int i = 0; i < cnt; i++) {
                if (vt_br_bits(&br, 1)) {
                    int sz = (i < 6) ? 16 : 64;
                    int last_s = 8, next_s = 8;
                    for (int j = 0; j < sz; j++) {
                        if (next_s != 0) {
                            next_s = (last_s + vt_br_se(&br) + 256) % 256;
                        }
                        last_s = (next_s == 0) ? last_s : next_s;
                    }
                }
            }
        }
    }

    (void)vt_br_ue(&br); // log2_max_frame_num_minus4
    uint32_t poc = vt_br_ue(&br);
    if (poc == 0) {
        (void)vt_br_ue(&br);
    } else if (poc == 1) {
        (void)vt_br_bits(&br, 1);
        (void)vt_br_se(&br);
        (void)vt_br_se(&br);
        uint32_t n_ref = vt_br_ue(&br);
        for (uint32_t i = 0; i < n_ref && br.bit_pos < total_bits; i++) {
            (void)vt_br_se(&br);
        }
    }
    uint32_t max_ref = vt_br_ue(&br);
    (void)vt_br_bits(&br, 1); // gaps_in_frame_num_value_allowed_flag
    (void)vt_br_ue(&br);      // pic_width_in_mbs_minus1
    (void)vt_br_ue(&br);      // pic_height_in_map_units_minus1
    if (!vt_br_bits(&br, 1)) { // frame_mbs_only_flag
        (void)vt_br_bits(&br, 1);
    }
    (void)vt_br_bits(&br, 1); // direct_8x8_inference_flag
    if (vt_br_bits(&br, 1)) { // frame_cropping_flag
        (void)vt_br_ue(&br);
        (void)vt_br_ue(&br);
        (void)vt_br_ue(&br);
        (void)vt_br_ue(&br);
    }
    if (br.bit_pos >= total_bits) return 0;

    size_t copy_until_bit = 0;
    int has_vui = (int)vt_br_bits(&br, 1);
    if (has_vui) {
        if (vt_br_bits(&br, 1)) { // aspect_ratio_info_present_flag
            if (vt_br_bits(&br, 8) == 255) {
                br.bit_pos += 32;
            }
        }
        if (vt_br_bits(&br, 1)) { // overscan_info_present_flag
            (void)vt_br_bits(&br, 1);
        }
        if (vt_br_bits(&br, 1)) { // video_signal_type_present_flag
            br.bit_pos += 4;
            if (vt_br_bits(&br, 1)) { // colour_description_present_flag
                br.bit_pos += 24;
            }
        }
        if (vt_br_bits(&br, 1)) { // chroma_loc_info_present_flag
            (void)vt_br_ue(&br);
            (void)vt_br_ue(&br);
        }
        if (vt_br_bits(&br, 1)) { // timing_info_present_flag
            br.bit_pos += 65;
        }
        if (br.bit_pos + 4 > total_bits) return 0;
        if (vt_br_bits(&br, 1)) return 0; // nal_hrd_parameters_present_flag
        if (vt_br_bits(&br, 1)) return 0; // vcl_hrd_parameters_present_flag
        (void)vt_br_bits(&br, 1);         // pic_struct_present_flag
        copy_until_bit = br.bit_pos;
        if (vt_br_bits(&br, 1)) return 0; // bitstream_restriction_flag already set
    } else {
        copy_until_bit = br.bit_pos - 1;
    }

    uint8_t new_rbsp[288];
    VTBitWriter bw = { new_rbsp, sizeof(new_rbsp), 0, 0 };
    for (size_t i = 0; i < copy_until_bit; i++) {
        uint32_t b = (rbsp[i >> 3] >> (7 - (int)(i & 7))) & 1u;
        vt_bw_bit(&bw, b);
    }
    if (!has_vui) {
        vt_bw_bit(&bw, 1); // vui_parameters_present_flag = 1
        vt_bw_bits(&bw, 0, 8); // aspect/overscan/video/chroma/timing/nal_hrd/vcl_hrd/pic_struct = 0
    }
    vt_bw_bit(&bw, 1);                         // bitstream_restriction_flag = 1
    vt_bw_bit(&bw, 1);                         // motion_vectors_over_pic_boundaries_flag = 1
    vt_bw_ue(&bw, 0);                          // max_bytes_per_pic_denom = 0
    vt_bw_ue(&bw, 0);                          // max_bits_per_mb_denom = 0
    vt_bw_ue(&bw, 11);                         // log2_max_mv_length_horizontal = 11
    vt_bw_ue(&bw, 11);                         // log2_max_mv_length_vertical = 11
    vt_bw_ue(&bw, 0);                          // max_num_reorder_frames = 0 (ZERO REORDER!)
    vt_bw_ue(&bw, (max_ref > 0) ? max_ref : 1); // max_dec_frame_buffering
    vt_bw_bit(&bw, 1);                         // rbsp_stop_one_bit
    while ((bw.bit_pos & 7) != 0) {
        vt_bw_bit(&bw, 0);
    }
    if (bw.overflow) return 0;

    out_nalu[0] = nalu[0];
    size_t epb_len = vt_add_epb(new_rbsp, bw.bit_pos >> 3, out_nalu + 1, out_cap - 1);
    if (epb_len == 0) return 0;
    return 1 + epb_len;
}

static void vt_parse_h264_sps(const uint8_t *nalu, size_t len, int32_t *out_profile, int32_t *out_chroma) {
    if (!nalu || len < 4) return;
    uint8_t rbsp[256];
    size_t rlen = vt_strip_epb(nalu + 1, len - 1, rbsp, sizeof(rbsp));
    VTBitReader br = { rbsp, rlen, 0 };
    uint32_t profile_idc = vt_br_bits(&br, 8);
    (void)vt_br_bits(&br, 8); // constraint flags
    (void)vt_br_bits(&br, 8); // level_idc
    (void)vt_br_ue(&br);      // seq_parameter_set_id
    int32_t chroma_idc = 1;
    if (profile_idc == 100 || profile_idc == 110 || profile_idc == 122 || profile_idc == 244 ||
        profile_idc == 44 || profile_idc == 83 || profile_idc == 86 || profile_idc == 118 || profile_idc == 128) {
        chroma_idc = (int32_t)vt_br_ue(&br);
    }
    if (out_profile) *out_profile = (int32_t)profile_idc;
    if (out_chroma) *out_chroma = chroma_idc;
}

static void vt_parse_hevc_sps(const uint8_t *nalu, size_t len, int32_t *out_profile, int32_t *out_chroma) {
    if (!nalu || len < 16) return;
    uint8_t rbsp[256];
    size_t rlen = vt_strip_epb(nalu + 2, len - 2, rbsp, sizeof(rbsp));
    VTBitReader br = { rbsp, rlen, 0 };
    (void)vt_br_bits(&br, 4); // sps_video_parameter_set_id
    uint32_t max_sub = vt_br_bits(&br, 3);
    (void)vt_br_bits(&br, 1); // sps_temporal_id_nesting_flag
    (void)vt_br_bits(&br, 2); // general_profile_space
    (void)vt_br_bits(&br, 1); // general_tier_flag
    uint32_t profile_idc = vt_br_bits(&br, 5);
    br.bit_pos += 32 + 48 + 8; // compat + constraint + level_idc
    uint32_t sl_prof[8] = {0}, sl_lvl[8] = {0};
    for (uint32_t i = 0; i < max_sub && i < 8; i++) {
        sl_prof[i] = vt_br_bits(&br, 1);
        sl_lvl[i] = vt_br_bits(&br, 1);
    }
    if (max_sub > 0) {
        for (uint32_t i = max_sub; i < 8; i++) br.bit_pos += 2;
    }
    for (uint32_t i = 0; i < max_sub && i < 8; i++) {
        if (sl_prof[i]) br.bit_pos += 88;
        if (sl_lvl[i]) br.bit_pos += 8;
    }
    (void)vt_br_ue(&br); // sps_seq_parameter_set_id
    int32_t chroma_idc = (int32_t)vt_br_ue(&br);
    if (out_profile) *out_profile = (int32_t)profile_idc;
    if (out_chroma) *out_chroma = chroma_idc;
}

static int ensure_buffer_cap(uint8_t **buf, size_t *cap, size_t need) {
    if (need <= *cap) {
        return 1;
    }
    size_t next = (*cap == 0) ? 65536 : *cap;
    while (next < need) {
        next *= 2;
    }
    uint8_t *grown = (uint8_t *)realloc(*buf, next);
    if (!grown) {
        return 0;
    }
    *buf = grown;
    *cap = next;
    return 1;
}

static int append_annexb_nalu(VTEncoderHandle *enc, const uint8_t *nalu, size_t nalu_len) {
    if (!nalu || nalu_len == 0) {
        return 1;
    }
    size_t need = enc->out_len + 4 + nalu_len;
    if (!ensure_buffer_cap(&enc->out_buf, &enc->out_cap, need)) {
        return 0;
    }
    uint8_t *dst = enc->out_buf + enc->out_len;
    dst[0] = 0x00;
    dst[1] = 0x00;
    dst[2] = 0x00;
    dst[3] = 0x01;
    memcpy(dst + 4, nalu, nalu_len);
    enc->out_len = need;
    return 1;
}

static uint32_t read_be_uint(const uint8_t *p, int len) {
    uint32_t v = 0;
    for (int i = 0; i < len; i++) {
        v = (v << 8) | (uint32_t)p[i];
    }
    return v;
}

static void vt_output_callback(
    void *outputCallbackRefCon,
    void *sourceFrameRefCon,
    OSStatus status,
    VTEncodeInfoFlags infoFlags,
    CMSampleBufferRef sampleBuffer
) {
    (void)outputCallbackRefCon;
    VTFrameCallbackCtx *ctx = (VTFrameCallbackCtx *)sourceFrameRefCon;
    if (!ctx || !ctx->enc) {
        return;
    }
    VTEncoderHandle *enc = ctx->enc;

    if (status != noErr) {
        ctx->status = status;
        ctx->done_ns = monotonic_now_ns();
        if (enc->frame_sem) dispatch_semaphore_signal(enc->frame_sem);
        return;
    }
    if ((infoFlags & kVTEncodeInfo_FrameDropped) != 0 || sampleBuffer == NULL) {
        ctx->dropped = 1;
        ctx->done_ns = monotonic_now_ns();
        if (enc->frame_sem) dispatch_semaphore_signal(enc->frame_sem);
        return;
    }
    if (!CMSampleBufferDataIsReady(sampleBuffer)) {
        ctx->status = kCMSampleBufferError_RequiredParameterMissing;
        ctx->done_ns = monotonic_now_ns();
        if (enc->frame_sem) dispatch_semaphore_signal(enc->frame_sem);
        return;
    }

    int32_t is_keyframe = 1;
    CFArrayRef attachments = CMSampleBufferGetSampleAttachmentsArray(sampleBuffer, false);
    if (attachments != NULL && CFArrayGetCount(attachments) > 0) {
        CFDictionaryRef dict = (CFDictionaryRef)CFArrayGetValueAtIndex(attachments, 0);
        if (dict != NULL) {
            CFBooleanRef notSync = (CFBooleanRef)CFDictionaryGetValue(dict, kCMSampleAttachmentKey_NotSync);
            if (notSync != NULL && CFBooleanGetValue(notSync)) {
                is_keyframe = 0;
            }
        }
    }

    enc->out_len = 0;

    CMFormatDescriptionRef fmt = CMSampleBufferGetFormatDescription(sampleBuffer);
    int nal_hdr_len = 4;
    if (fmt != NULL) {
        size_t param_count = 0;
        if (enc->codec_type == VT_CODEC_HEVC) {
            OSStatus ps = CMVideoFormatDescriptionGetHEVCParameterSetAtIndex(
                fmt, 0, NULL, NULL, &param_count, &nal_hdr_len
            );
            if (ps != noErr) {
                nal_hdr_len = 4;
                param_count = 0;
            }
            if (is_keyframe && param_count > 0) {
                for (size_t i = 0; i < param_count; i++) {
                    const uint8_t *param_ptr = NULL;
                    size_t param_size = 0;
                    if (CMVideoFormatDescriptionGetHEVCParameterSetAtIndex(
                            fmt, i, &param_ptr, &param_size, NULL, NULL) == noErr) {
                        if (!append_annexb_nalu(enc, param_ptr, param_size)) {
                            ctx->status = memFullErr;
                            ctx->done_ns = monotonic_now_ns();
                            if (enc->frame_sem) dispatch_semaphore_signal(enc->frame_sem);
                            return;
                        }
                    }
                }
            }
        } else {
            OSStatus ps = CMVideoFormatDescriptionGetH264ParameterSetAtIndex(
                fmt, 0, NULL, NULL, &param_count, &nal_hdr_len
            );
            if (ps != noErr) {
                nal_hdr_len = 4;
                param_count = 0;
            }
            if (is_keyframe && param_count > 0) {
                for (size_t i = 0; i < param_count; i++) {
                    const uint8_t *param_ptr = NULL;
                    size_t param_size = 0;
                    if (CMVideoFormatDescriptionGetH264ParameterSetAtIndex(
                            fmt, i, &param_ptr, &param_size, NULL, NULL) == noErr) {
                        uint8_t patched_sps[320];
                        if (param_ptr && param_size > 0 && (param_ptr[0] & 0x1fu) == 7) {
                            size_t patched_len = vt_patch_h264_sps_zero_reorder(
                                param_ptr, param_size, patched_sps, sizeof(patched_sps)
                            );
                            if (patched_len > 0) {
                                param_ptr = patched_sps;
                                param_size = patched_len;
                            }
                        }
                        if (!append_annexb_nalu(enc, param_ptr, param_size)) {
                            ctx->status = memFullErr;
                            ctx->done_ns = monotonic_now_ns();
                            if (enc->frame_sem) dispatch_semaphore_signal(enc->frame_sem);
                            return;
                        }
                    }
                }
            }
        }
    }
    if (nal_hdr_len != 1 && nal_hdr_len != 2 && nal_hdr_len != 4) {
        nal_hdr_len = 4;
    }

    CMBlockBufferRef block_buf = CMSampleBufferGetDataBuffer(sampleBuffer);
    if (block_buf == NULL) {
        ctx->status = kCMSampleBufferError_RequiredParameterMissing;
        ctx->done_ns = monotonic_now_ns();
        if (enc->frame_sem) dispatch_semaphore_signal(enc->frame_sem);
        return;
    }

    size_t total_len = CMBlockBufferGetDataLength(block_buf);
    if (total_len == 0) {
        ctx->dropped = 1;
        ctx->done_ns = monotonic_now_ns();
        if (enc->frame_sem) dispatch_semaphore_signal(enc->frame_sem);
        return;
    }

    const uint8_t *data_ptr = NULL;
    if (CMBlockBufferIsRangeContiguous(block_buf, 0, total_len)) {
        size_t len_at_offset = 0;
        char *raw_ptr = NULL;
        OSStatus bp = CMBlockBufferGetDataPointer(block_buf, 0, &len_at_offset, &total_len, &raw_ptr);
        if (bp != noErr || raw_ptr == NULL || len_at_offset < total_len) {
            ctx->status = (bp != noErr) ? bp : kCMBlockBufferBadLengthParameterErr;
            ctx->done_ns = monotonic_now_ns();
            if (enc->frame_sem) dispatch_semaphore_signal(enc->frame_sem);
            return;
        }
        data_ptr = (const uint8_t *)raw_ptr;
    } else {
        if (!ensure_buffer_cap(&enc->scratch_buf, &enc->scratch_cap, total_len)) {
            ctx->status = memFullErr;
            ctx->done_ns = monotonic_now_ns();
            if (enc->frame_sem) dispatch_semaphore_signal(enc->frame_sem);
            return;
        }
        OSStatus cp = CMBlockBufferCopyDataBytes(block_buf, 0, total_len, enc->scratch_buf);
        if (cp != noErr) {
            ctx->status = cp;
            ctx->done_ns = monotonic_now_ns();
            if (enc->frame_sem) dispatch_semaphore_signal(enc->frame_sem);
            return;
        }
        data_ptr = enc->scratch_buf;
    }

    size_t pos = 0;
    while (pos + (size_t)nal_hdr_len <= total_len) {
        uint32_t nalu_len = read_be_uint(data_ptr + pos, nal_hdr_len);
        pos += (size_t)nal_hdr_len;
        if (nalu_len == 0) {
            continue;
        }
        if (pos + (size_t)nalu_len > total_len) {
            ctx->status = kCMBlockBufferBadLengthParameterErr;
            ctx->done_ns = monotonic_now_ns();
            if (enc->frame_sem) dispatch_semaphore_signal(enc->frame_sem);
            return;
        }
        if (!append_annexb_nalu(enc, data_ptr + pos, (size_t)nalu_len)) {
            ctx->status = memFullErr;
            ctx->done_ns = monotonic_now_ns();
            if (enc->frame_sem) dispatch_semaphore_signal(enc->frame_sem);
            return;
        }
        pos += (size_t)nalu_len;
    }

    ctx->status = noErr;
    ctx->has_output = (enc->out_len > 0) ? 1 : 0;
    ctx->is_keyframe = is_keyframe;
    ctx->out_size = (int32_t)enc->out_len;
    ctx->done_ns = monotonic_now_ns();
    if (enc->frame_sem) dispatch_semaphore_signal(enc->frame_sem);
}

static OSStatus set_cf_int32(VTCompressionSessionRef session, CFStringRef key, int32_t val) {
    CFNumberRef num = CFNumberCreate(kCFAllocatorDefault, kCFNumberSInt32Type, &val);
    if (!num) return memFullErr;
    OSStatus s = VTSessionSetProperty(session, key, num);
    CFRelease(num);
    return s;
}

static OSStatus set_cf_float64(VTCompressionSessionRef session, CFStringRef key, double val) {
    CFNumberRef num = CFNumberCreate(kCFAllocatorDefault, kCFNumberFloat64Type, &val);
    if (!num) return memFullErr;
    OSStatus s = VTSessionSetProperty(session, key, num);
    CFRelease(num);
    return s;
}

static OSStatus apply_rate_properties(
    VTCompressionSessionRef session,
    int32_t bitrate_kbps,
    int32_t max_bitrate_kbps,
    float quality
) {
    OSStatus err = noErr;
    if (bitrate_kbps > 0) {
        int32_t bps = bitrate_kbps * 1000;
        CFNumberRef avg_num = CFNumberCreate(kCFAllocatorDefault, kCFNumberSInt32Type, &bps);
        if (avg_num) {
            OSStatus s = VTSessionSetProperty(session, kVTCompressionPropertyKey_AverageBitRate, avg_num);
            CFRelease(avg_num);
            if (s != noErr && s != kVTPropertyNotSupportedErr) {
                err = s;
            }
        }
        int32_t cap_kbps = max_bitrate_kbps > 0 ? max_bitrate_kbps : (bitrate_kbps * 3) / 2;
        if (cap_kbps < bitrate_kbps) {
            cap_kbps = bitrate_kbps;
        }
        double bytes_per_sec = ((double)cap_kbps * 1000.0) / 8.0;
        double window_sec = 1.0;
        CFNumberRef n_bytes = CFNumberCreate(kCFAllocatorDefault, kCFNumberFloat64Type, &bytes_per_sec);
        CFNumberRef n_secs = CFNumberCreate(kCFAllocatorDefault, kCFNumberFloat64Type, &window_sec);
        if (n_bytes && n_secs) {
            const void *vals[2] = { n_bytes, n_secs };
            CFArrayRef limits = CFArrayCreate(kCFAllocatorDefault, vals, 2, &kCFTypeArrayCallBacks);
            if (limits) {
                OSStatus s = VTSessionSetProperty(session, kVTCompressionPropertyKey_DataRateLimits, limits);
                (void)s;
                CFRelease(limits);
            }
        }
        if (n_bytes) CFRelease(n_bytes);
        if (n_secs) CFRelease(n_secs);
    }
    if (quality > 0.0f && quality <= 1.0f && bitrate_kbps <= 0) {
        CFNumberRef q_num = CFNumberCreate(kCFAllocatorDefault, kCFNumberFloat32Type, &quality);
        if (q_num) {
            OSStatus s = VTSessionSetProperty(session, kVTCompressionPropertyKey_Quality, q_num);
            CFRelease(q_num);
            if (s != noErr && s != kVTPropertyNotSupportedErr) {
                err = s;
            }
        }
    }
    return err;
}

static CVPixelBufferPoolRef create_iosurface_pool(int32_t width, int32_t height, OSType fmt) {
    int32_t align = 64;
    CFMutableDictionaryRef attrs = CFDictionaryCreateMutable(
        kCFAllocatorDefault, 6, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks
    );
    if (!attrs) return NULL;

    CFNumberRef cf_fmt = CFNumberCreate(kCFAllocatorDefault, kCFNumberSInt32Type, &fmt);
    CFNumberRef cf_w = CFNumberCreate(kCFAllocatorDefault, kCFNumberSInt32Type, &width);
    CFNumberRef cf_h = CFNumberCreate(kCFAllocatorDefault, kCFNumberSInt32Type, &height);
    CFNumberRef cf_align = CFNumberCreate(kCFAllocatorDefault, kCFNumberSInt32Type, &align);
    CFDictionaryRef io_props = CFDictionaryCreate(
        kCFAllocatorDefault, NULL, NULL, 0, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks
    );

    CFDictionarySetValue(attrs, kCVPixelBufferPixelFormatTypeKey, cf_fmt);
    CFDictionarySetValue(attrs, kCVPixelBufferWidthKey, cf_w);
    CFDictionarySetValue(attrs, kCVPixelBufferHeightKey, cf_h);
    CFDictionarySetValue(attrs, kCVPixelBufferBytesPerRowAlignmentKey, cf_align);
    CFDictionarySetValue(attrs, kCVPixelBufferIOSurfacePropertiesKey, io_props);
    CFDictionarySetValue(attrs, kCVPixelBufferMetalCompatibilityKey, kCFBooleanTrue);

    CVPixelBufferPoolRef pool = NULL;
    CVPixelBufferPoolCreate(kCFAllocatorDefault, NULL, attrs, &pool);

    CFRelease(cf_fmt);
    CFRelease(cf_w);
    CFRelease(cf_h);
    CFRelease(cf_align);
    CFRelease(io_props);
    CFRelease(attrs);
    return pool;
}

static CVPixelBufferPoolRef create_iosurface_bgra_pool(int32_t width, int32_t height) {
    return create_iosurface_pool(width, height, kCVPixelFormatType_32BGRA);
}

static CFStringRef select_profile_level(int32_t codec_type, int32_t chroma_mode) {
    if (codec_type == VT_CODEC_HEVC) {
        if (chroma_mode == VT_CHROMA_444) {
            return CFSTR("HEVC_Main444_AutoLevel");
        }
        return kVTProfileLevel_HEVC_Main_AutoLevel;
    }
    if (chroma_mode == VT_CHROMA_444) {
        return CFSTR("H264_High444Predictive_AutoLevel");
    }
    return kVTProfileLevel_H264_High_AutoLevel;
}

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
) {
    if (out_status) *out_status = noErr;
    if (width <= 0 || height <= 0) {
        if (out_status) *out_status = paramErr;
        return NULL;
    }
    if (fps <= 0) fps = 60;
    if (bitrate_kbps <= 0) bitrate_kbps = 8000;

    VTEncoderHandle *enc = (VTEncoderHandle *)calloc(1, sizeof(VTEncoderHandle));
    if (!enc) {
        if (out_status) *out_status = memFullErr;
        return NULL;
    }
    pthread_mutex_init(&enc->mu, NULL);
    enc->width = width;
    enc->height = height;
    enc->fps = fps;
    enc->codec_type = (codec_type == VT_CODEC_HEVC) ? VT_CODEC_HEVC : VT_CODEC_H264;
    enc->chroma_mode = (chroma_mode == VT_CHROMA_444) ? VT_CHROMA_444 : VT_CHROMA_420;
    enc->bitrate_kbps = bitrate_kbps;
    enc->max_bitrate_kbps = max_bitrate_kbps;
    enc->low_latency = low_latency ? 1 : 0;

    enc->frame_sem = dispatch_semaphore_create(0);

    CMVideoCodecType cm_codec = (enc->codec_type == VT_CODEC_HEVC)
        ? kCMVideoCodecType_HEVC
        : kCMVideoCodecType_H264;

    // Require Apple Silicon AVE hardware encoder (com.apple.videotoolbox.videoencoder.ave.avc / ave.hevc).
    // Deliberately omit EnableLowLatencyRateControl because on macOS Apple Silicon it redirects to
    // h264.rtvc (hw=0, ~1.8x slower than AVE silicon); RealTime=true + AllowFrameReordering=false +
    // MaxFrameDelayCount=0 + MaximizePowerEfficiency=false achieves true AVE hardware zero-B-frame latency.
    CFMutableDictionaryRef spec = CFDictionaryCreateMutable(
        kCFAllocatorDefault, 3, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks
    );
    CFDictionarySetValue(spec, kVTVideoEncoderSpecification_EnableHardwareAcceleratedVideoEncoder, kCFBooleanTrue);
    CFDictionarySetValue(spec, kVTVideoEncoderSpecification_RequireHardwareAcceleratedVideoEncoder, kCFBooleanTrue);

    int32_t required_hw_succeeded = 0;
    OSStatus status = VTCompressionSessionCreate(
        kCFAllocatorDefault,
        width,
        height,
        cm_codec,
        spec,
        NULL,
        kCFAllocatorDefault,
        vt_output_callback,
        enc,
        &enc->session
    );
    if (status == noErr) {
        required_hw_succeeded = 1;
    }

    if (status != noErr) {
        CFDictionaryRemoveValue(spec, kVTVideoEncoderSpecification_RequireHardwareAcceleratedVideoEncoder);
        status = VTCompressionSessionCreate(
            kCFAllocatorDefault,
            width,
            height,
            cm_codec,
            spec,
            NULL,
            kCFAllocatorDefault,
            vt_output_callback,
            enc,
            &enc->session
        );
    }

    CFRelease(spec);

    if (status != noErr || enc->session == NULL) {
        if (out_status) *out_status = (int32_t)status;
        if (enc->frame_sem) dispatch_release(enc->frame_sem);
        pthread_mutex_destroy(&enc->mu);
        free(enc);
        return NULL;
    }

    // Configure ultra-low-latency 60/120 Hz Apple Silicon AVE hardware profile (zero B-frames).
    VTSessionSetProperty(enc->session, kVTCompressionPropertyKey_RealTime, kCFBooleanTrue);
    VTSessionSetProperty(enc->session, kVTCompressionPropertyKey_AllowFrameReordering, kCFBooleanFalse);
    VTSessionSetProperty(enc->session, kVTCompressionPropertyKey_AllowTemporalCompression, kCFBooleanTrue);
    VTSessionSetProperty(enc->session, kVTCompressionPropertyKey_MaximizePowerEfficiency, kCFBooleanFalse);

    CFStringRef prof = select_profile_level(enc->codec_type, enc->chroma_mode);
    OSStatus prof_status = VTSessionSetProperty(enc->session, kVTCompressionPropertyKey_ProfileLevel, prof);
    if (enc->chroma_mode == VT_CHROMA_444 && prof_status != noErr) {
        if (out_status) *out_status = (int32_t)prof_status;
        VTCompressionSessionInvalidate(enc->session);
        CFRelease(enc->session);
        if (enc->frame_sem) dispatch_release(enc->frame_sem);
        pthread_mutex_destroy(&enc->mu);
        free(enc);
        return NULL;
    }
    if (enc->codec_type == VT_CODEC_H264) {
        VTSessionSetProperty(enc->session, kVTCompressionPropertyKey_H264EntropyMode, kVTH264EntropyMode_CABAC);
    }

    if (enc->low_latency) {
        if (@available(macOS 11.0, *)) {
            VTSessionSetProperty(enc->session, kVTCompressionPropertyKey_PrioritizeEncodingSpeedOverQuality, kCFBooleanTrue);
        }
    }

    // Infinite GOP: emit keyframes only on initial frame or explicit ForceKeyFrame.
    set_cf_int32(enc->session, kVTCompressionPropertyKey_MaxKeyFrameInterval, 0);
    set_cf_float64(enc->session, kVTCompressionPropertyKey_MaxKeyFrameIntervalDuration, 0.0);
    set_cf_int32(enc->session, kVTCompressionPropertyKey_ExpectedFrameRate, fps);
    // Request 0-frame delay (strictly zero frame buffering; AVE may return kVTPropertyNotSupportedErr -12900
    // while honoring zero-delay via RealTime=true + AllowFrameReordering=false).
    enc->max_delay_status = (int32_t)set_cf_int32(enc->session, kVTCompressionPropertyKey_MaxFrameDelayCount, 0);

    // Explicit Rec.709 colorimetry for accurate WebCodecs RGB output.
    VTSessionSetProperty(enc->session, kVTCompressionPropertyKey_ColorPrimaries, kCVImageBufferColorPrimaries_ITU_R_709_2);
    VTSessionSetProperty(enc->session, kVTCompressionPropertyKey_TransferFunction, kCVImageBufferTransferFunction_ITU_R_709_2);
    VTSessionSetProperty(enc->session, kVTCompressionPropertyKey_YCbCrMatrix, kCVImageBufferYCbCrMatrix_ITU_R_709_2);

    apply_rate_properties(enc->session, bitrate_kbps, max_bitrate_kbps, 0.0f);

    status = VTCompressionSessionPrepareToEncodeFrames(enc->session);
    if (status != noErr) {
        if (out_status) *out_status = (int32_t)status;
        VTCompressionSessionInvalidate(enc->session);
        CFRelease(enc->session);
        if (enc->frame_sem) dispatch_release(enc->frame_sem);
        pthread_mutex_destroy(&enc->mu);
        free(enc);
        return NULL;
    }

    enc->using_hw = required_hw_succeeded;
    CFBooleanRef hw_used = NULL;
    if (VTSessionCopyProperty(
            enc->session,
            kVTCompressionPropertyKey_UsingHardwareAcceleratedVideoEncoder,
            kCFAllocatorDefault,
            &hw_used) == noErr && hw_used != NULL) {
        enc->using_hw = CFBooleanGetValue(hw_used) ? 1 : 0;
        CFRelease(hw_used);
    }

    CFStringRef enc_id = NULL;
    if (VTSessionCopyProperty(
            enc->session,
            kVTCompressionPropertyKey_EncoderID,
            kCFAllocatorDefault,
            &enc_id) == noErr && enc_id != NULL) {
        CFStringGetCString(enc_id, enc->encoder_id, (CFIndex)sizeof(enc->encoder_id), kCFStringEncodingUTF8);
        CFRelease(enc_id);
        if (strstr(enc->encoder_id, ".ave.") != NULL || strstr(enc->encoder_id, ".gva.") != NULL) {
            enc->using_hw = 1;
        }
    }

    return enc;
}

typedef struct {
    dispatch_semaphore_t sem;
    int32_t is_hevc;
    OSStatus status;
    uint8_t sps[256];
    size_t sps_len;
} VTProbeCtx;

static void vt_probe_cb(
    void *ref,
    void *fref,
    OSStatus status,
    VTEncodeInfoFlags flags,
    CMSampleBufferRef sbuf
) {
    (void)ref;
    (void)flags;
    VTProbeCtx *ctx = (VTProbeCtx *)fref;
    if (!ctx) return;
    ctx->status = status;
    if (status == noErr && sbuf) {
        CMFormatDescriptionRef fmt = CMSampleBufferGetFormatDescription(sbuf);
        if (fmt) {
            const uint8_t *p = NULL;
            size_t sz = 0;
            if (ctx->is_hevc) {
                if (CMVideoFormatDescriptionGetHEVCParameterSetAtIndex(fmt, 1, &p, &sz, NULL, NULL) == noErr &&
                    p && sz < sizeof(ctx->sps)) {
                    memcpy(ctx->sps, p, sz);
                    ctx->sps_len = sz;
                }
            } else {
                if (CMVideoFormatDescriptionGetH264ParameterSetAtIndex(fmt, 0, &p, &sz, NULL, NULL) == noErr &&
                    p && sz < sizeof(ctx->sps)) {
                    memcpy(ctx->sps, p, sz);
                    ctx->sps_len = sz;
                }
            }
        }
    }
    dispatch_semaphore_signal(ctx->sem);
}

void vt_probe_chroma444(int32_t codec_type, VTChroma444ProbeResult *out) {
    OSType fmt = (codec_type == VT_CODEC_HEVC)
        ? kCVPixelFormatType_444YpCbCr8BiPlanarFullRange
        : kCVPixelFormatType_32BGRA;
    vt_probe_chroma444_fmt(codec_type, (uint32_t)fmt, out);
}

void vt_probe_chroma444_fmt(int32_t codec_type, uint32_t pixel_format, VTChroma444ProbeResult *out) {
    if (!out) return;
    memset(out, 0, sizeof(*out));
    out->sps_profile_idc = -1;
    out->sps_chroma_idc = -1;

    int32_t is_hevc = (codec_type == VT_CODEC_HEVC) ? 1 : 0;
    CMVideoCodecType cm_codec = is_hevc ? kCMVideoCodecType_HEVC : kCMVideoCodecType_H264;

    CFMutableDictionaryRef spec = CFDictionaryCreateMutable(
        kCFAllocatorDefault, 3, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks
    );
    CFDictionarySetValue(spec, kVTVideoEncoderSpecification_EnableHardwareAcceleratedVideoEncoder, kCFBooleanTrue);
    CFDictionarySetValue(spec, kVTVideoEncoderSpecification_RequireHardwareAcceleratedVideoEncoder, kCFBooleanTrue);

    VTCompressionSessionRef sess = NULL;
    OSStatus st = VTCompressionSessionCreate(
        kCFAllocatorDefault, 1920, 1080, cm_codec, spec, NULL, kCFAllocatorDefault, vt_probe_cb, NULL, &sess
    );
    CFRelease(spec);
    out->create_status = (int32_t)st;
    if (st != noErr || !sess) {
        return;
    }

    VTSessionSetProperty(sess, kVTCompressionPropertyKey_RealTime, kCFBooleanTrue);
    VTSessionSetProperty(sess, kVTCompressionPropertyKey_AllowFrameReordering, kCFBooleanFalse);
    set_cf_int32(sess, kVTCompressionPropertyKey_ExpectedFrameRate, 120);
    out->max_delay_status = (int32_t)set_cf_int32(sess, kVTCompressionPropertyKey_MaxFrameDelayCount, 0);

    CFStringRef prof = select_profile_level(codec_type, VT_CHROMA_444);
    out->profile_status = (int32_t)VTSessionSetProperty(sess, kVTCompressionPropertyKey_ProfileLevel, prof);
    out->prepare_status = (int32_t)VTCompressionSessionPrepareToEncodeFrames(sess);

    CFBooleanRef hw_used = NULL;
    if (VTSessionCopyProperty(
            sess, kVTCompressionPropertyKey_UsingHardwareAcceleratedVideoEncoder, kCFAllocatorDefault, &hw_used
        ) == noErr && hw_used) {
        out->using_hw = CFBooleanGetValue(hw_used) ? 1 : 0;
        CFRelease(hw_used);
    }
    CFStringRef enc_id = NULL;
    if (VTSessionCopyProperty(sess, kVTCompressionPropertyKey_EncoderID, kCFAllocatorDefault, &enc_id) == noErr && enc_id) {
        CFStringGetCString(enc_id, out->encoder_id, (CFIndex)sizeof(out->encoder_id), kCFStringEncodingUTF8);
        CFRelease(enc_id);
        if (strstr(out->encoder_id, ".ave.") != NULL || strstr(out->encoder_id, ".gva.") != NULL) {
            out->using_hw = 1;
        }
    }

    if (out->profile_status == noErr && out->prepare_status == noErr) {
        OSType fmt = (pixel_format != 0) ? (OSType)pixel_format : kCVPixelFormatType_32BGRA;
        CVPixelBufferPoolRef pool = create_iosurface_pool(1920, 1080, fmt);
        CVPixelBufferRef pb = NULL;
        if (pool && CVPixelBufferPoolCreatePixelBuffer(kCFAllocatorDefault, pool, &pb) == kCVReturnSuccess && pb) {
            CVBufferSetAttachment(pb, kCVImageBufferColorPrimariesKey, kCVImageBufferColorPrimaries_ITU_R_709_2, kCVAttachmentMode_ShouldPropagate);
            CVBufferSetAttachment(pb, kCVImageBufferTransferFunctionKey, kCVImageBufferTransferFunction_ITU_R_709_2, kCVAttachmentMode_ShouldPropagate);
            CVBufferSetAttachment(pb, kCVImageBufferYCbCrMatrixKey, kCVImageBufferYCbCrMatrix_ITU_R_709_2, kCVAttachmentMode_ShouldPropagate);
            VTProbeCtx ctx = {0};
            ctx.sem = dispatch_semaphore_create(0);
            ctx.is_hevc = is_hevc;
            OSStatus eSt = VTCompressionSessionEncodeFrame(
                sess, pb, CMTimeMake(0, 1000000), CMTimeMake(8333, 1000000), NULL, &ctx, NULL
            );
            if (eSt == noErr) {
                if (dispatch_semaphore_wait(ctx.sem, dispatch_time(DISPATCH_TIME_NOW, 2 * NSEC_PER_SEC)) != 0) {
                    VTCompressionSessionCompleteFrames(sess, kCMTimeInvalid);
                }
                out->encode_status = (int32_t)ctx.status;
                if (ctx.status == noErr && ctx.sps_len > 0) {
                    if (is_hevc) {
                        vt_parse_hevc_sps(ctx.sps, ctx.sps_len, &out->sps_profile_idc, &out->sps_chroma_idc);
                    } else {
                        vt_parse_h264_sps(ctx.sps, ctx.sps_len, &out->sps_profile_idc, &out->sps_chroma_idc);
                    }
                }
            } else {
                out->encode_status = (int32_t)eSt;
            }
            dispatch_release(ctx.sem);
            CVPixelBufferRelease(pb);
        } else {
            out->encode_status = kCVReturnInvalidPixelFormat;
        }
        if (pool) CVPixelBufferPoolRelease(pool);
    }

    VTCompressionSessionInvalidate(sess);
    CFRelease(sess);
}

void vt_encoder_destroy(VTEncoderHandle *enc) {
    if (!enc) return;
    pthread_mutex_lock(&enc->mu);
    if (enc->session) {
        VTCompressionSessionCompleteFrames(enc->session, kCMTimeInvalid);
        VTCompressionSessionInvalidate(enc->session);
        CFRelease(enc->session);
        enc->session = NULL;
    }
    if (enc->bgra_pool) {
        CVPixelBufferPoolRelease(enc->bgra_pool);
        enc->bgra_pool = NULL;
    }
    if (enc->frame_sem) {
        dispatch_release(enc->frame_sem);
        enc->frame_sem = NULL;
    }
    free(enc->out_buf);
    enc->out_buf = NULL;
    enc->out_cap = 0;
    enc->out_len = 0;
    free(enc->scratch_buf);
    enc->scratch_buf = NULL;
    enc->scratch_cap = 0;
    pthread_mutex_unlock(&enc->mu);
    pthread_mutex_destroy(&enc->mu);
    free(enc);
}

int32_t vt_encoder_using_hardware(VTEncoderHandle *enc) {
    if (!enc) return 0;
    return enc->using_hw;
}

int32_t vt_encoder_codec_type(VTEncoderHandle *enc) {
    if (!enc) return VT_CODEC_H264;
    return enc->codec_type;
}

int32_t vt_encoder_chroma_mode(VTEncoderHandle *enc) {
    if (!enc) return VT_CHROMA_420;
    return enc->chroma_mode;
}

int32_t vt_encoder_max_delay_status(VTEncoderHandle *enc) {
    if (!enc) return paramErr;
    return enc->max_delay_status;
}

const char *vt_encoder_id(VTEncoderHandle *enc) {
    if (!enc) return "";
    return enc->encoder_id;
}

int32_t vt_encoder_update_rate(
    VTEncoderHandle *enc,
    int32_t bitrate_kbps,
    int32_t max_bitrate_kbps,
    float quality
) {
    if (!enc) return paramErr;
    pthread_mutex_lock(&enc->mu);
    if (!enc->session) {
        pthread_mutex_unlock(&enc->mu);
        return paramErr;
    }
    OSStatus err = apply_rate_properties(enc->session, bitrate_kbps, max_bitrate_kbps, quality);
    if (err == noErr && bitrate_kbps > 0) {
        enc->bitrate_kbps = bitrate_kbps;
        enc->max_bitrate_kbps = max_bitrate_kbps;
    }
    pthread_mutex_unlock(&enc->mu);
    return (int32_t)err;
}

int32_t vt_encoder_encode_pixel_buffer(
    VTEncoderHandle *enc,
    void *cv_pixel_buffer,
    uint64_t pts_us,
    int32_t force_idr,
    VTEncodedOutput *out
) {
    if (!enc || !cv_pixel_buffer || !out) {
        return paramErr;
    }
    memset(out, 0, sizeof(*out));

    pthread_mutex_lock(&enc->mu);
    if (!enc->session) {
        pthread_mutex_unlock(&enc->mu);
        out->status = paramErr;
        return paramErr;
    }

    CVPixelBufferRef pb = (CVPixelBufferRef)cv_pixel_buffer;
    uint64_t t0_ns = monotonic_now_ns();

    int64_t pts_val = (pts_us > 0) ? (int64_t)pts_us : (int64_t)(enc->frame_count * (1000000ULL / (uint64_t)enc->fps));
    CMTime pts = CMTimeMake(pts_val, 1000000);
    CMTime duration = CMTimeMake(1000000 / enc->fps, 1000000);

    CFDictionaryRef frame_props = NULL;
    if (force_idr || enc->frame_count == 0) {
        const void *keys[1] = { kVTEncodeFrameOptionKey_ForceKeyFrame };
        const void *vals[1] = { kCFBooleanTrue };
        frame_props = CFDictionaryCreate(
            kCFAllocatorDefault, keys, vals, 1,
            &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks
        );
    }

    memset(&enc->active_ctx, 0, sizeof(enc->active_ctx));
    enc->active_ctx.enc = enc;
    enc->active_ctx.status = noErr;

    VTEncodeInfoFlags info_flags = 0;
    OSStatus status = VTCompressionSessionEncodeFrame(
        enc->session,
        pb,
        pts,
        duration,
        frame_props,
        &enc->active_ctx,
        &info_flags
    );
    if (frame_props) {
        CFRelease(frame_props);
    }

    if (status == noErr) {
        dispatch_time_t wait_limit = dispatch_time(DISPATCH_TIME_NOW, (int64_t)(200 * NSEC_PER_MSEC));
        if (dispatch_semaphore_wait(enc->frame_sem, wait_limit) != 0) {
            OSStatus comp = VTCompressionSessionCompleteFrames(enc->session, pts);
            if (comp != noErr && enc->active_ctx.status == noErr) {
                status = comp;
            }
            dispatch_semaphore_wait(enc->frame_sem, DISPATCH_TIME_NOW);
        }
    }

    uint64_t done_ns = (enc->active_ctx.done_ns > t0_ns) ? enc->active_ctx.done_ns : monotonic_now_ns();
    uint64_t elapsed_us = (done_ns - t0_ns) / 1000ULL;
    enc->frame_count++;

    if (status != noErr) {
        out->status = (int32_t)status;
        out->encode_us = (uint32_t)elapsed_us;
        pthread_mutex_unlock(&enc->mu);
        return (int32_t)status < 0 ? (int32_t)status : -1;
    }
    if (enc->active_ctx.status != noErr) {
        out->status = (int32_t)enc->active_ctx.status;
        out->encode_us = (uint32_t)elapsed_us;
        pthread_mutex_unlock(&enc->mu);
        return (int32_t)enc->active_ctx.status < 0 ? (int32_t)enc->active_ctx.status : -1;
    }
    if (enc->active_ctx.dropped || !enc->active_ctx.has_output) {
        out->encode_us = (uint32_t)elapsed_us;
        pthread_mutex_unlock(&enc->mu);
        return 0;
    }

    out->data = enc->out_buf;
    out->size = enc->active_ctx.out_size;
    out->is_keyframe = enc->active_ctx.is_keyframe;
    out->encode_us = (uint32_t)elapsed_us;
    out->status = noErr;

    pthread_mutex_unlock(&enc->mu);
    return enc->active_ctx.out_size;
}

int32_t vt_encoder_encode_bgra(
    VTEncoderHandle *enc,
    const uint8_t *bgra,
    int32_t stride,
    uint64_t pts_us,
    int32_t force_idr,
    VTEncodedOutput *out
) {
    if (!enc || !bgra || !out) return paramErr;
    pthread_mutex_lock(&enc->mu);
    if (!enc->bgra_pool) {
        enc->bgra_pool = create_iosurface_bgra_pool(enc->width, enc->height);
    }
    CVPixelBufferPoolRef pool = enc->bgra_pool;
    int32_t w = enc->width;
    int32_t h = enc->height;
    pthread_mutex_unlock(&enc->mu);

    if (!pool) return memFullErr;

    CVPixelBufferRef pb = NULL;
    CVReturn cr = CVPixelBufferPoolCreatePixelBuffer(kCFAllocatorDefault, pool, &pb);
    if (cr != kCVReturnSuccess || pb == NULL) {
        return (int32_t)cr;
    }

    CVPixelBufferLockBaseAddress(pb, 0);
    uint8_t *dst = (uint8_t *)CVPixelBufferGetBaseAddress(pb);
    size_t dst_stride = CVPixelBufferGetBytesPerRow(pb);
    size_t row_bytes = (size_t)w * 4;
    if (stride <= 0) stride = w * 4;
    if ((size_t)stride == dst_stride && dst_stride == row_bytes) {
        memcpy(dst, bgra, row_bytes * (size_t)h);
    } else {
        for (int32_t y = 0; y < h; y++) {
            memcpy(dst + (size_t)y * dst_stride, bgra + (size_t)y * (size_t)stride, row_bytes);
        }
    }
    CVPixelBufferUnlockBaseAddress(pb, 0);

    int32_t rc = vt_encoder_encode_pixel_buffer(enc, pb, pts_us, force_idr, out);
    CVPixelBufferRelease(pb);
    return rc;
}

void vt_pixel_buffer_retain(void *cv_pixel_buffer) {
    if (cv_pixel_buffer) {
        CVPixelBufferRetain((CVPixelBufferRef)cv_pixel_buffer);
    }
}

void vt_pixel_buffer_release(void *cv_pixel_buffer) {
    if (cv_pixel_buffer) {
        CVPixelBufferRelease((CVPixelBufferRef)cv_pixel_buffer);
    }
}

// ============================================================================
// High-Contrast Top-Left Glass-to-Glass Latency Barcode (80 bits = 10 bytes)
// Matches Go EncodeBarcodePayload() and WebUI decodeBarcode() bit-for-bit:
//   bezel: (0..336, 0..40) solid pure black (quiet zone)
//   cells: 2 rows x 40 cols of 8x12px at origin (8, 8)
//     byte 0:    0xA5 sync magic
//     bytes 1..3: frame_idx (24-bit big-endian)
//     bytes 4..7: uint32(wall_unix_us / 1000) (Unix wall ms, big-endian)
//     byte 8:    uint8((wall_unix_us % 1000) / 4) (4us sub-ms fraction)
//     byte 9:    rotating XOR checksum over bytes 0..8 (init 0x5A)
// ============================================================================

static void build_barcode_bytes(uint64_t frame_idx, uint64_t wall_unix_us, uint8_t payload[10]) {
    payload[0] = 0xA5u;
    uint32_t f24 = (uint32_t)(frame_idx & 0xFFFFFFu);
    payload[1] = (uint8_t)(f24 >> 16);
    payload[2] = (uint8_t)(f24 >> 8);
    payload[3] = (uint8_t)(f24);
    uint32_t wall_ms = (uint32_t)(wall_unix_us / 1000ULL);
    payload[4] = (uint8_t)(wall_ms >> 24);
    payload[5] = (uint8_t)(wall_ms >> 16);
    payload[6] = (uint8_t)(wall_ms >> 8);
    payload[7] = (uint8_t)(wall_ms);
    payload[8] = (uint8_t)((wall_unix_us % 1000ULL) / 4ULL);
    uint8_t cksum = 0x5Au;
    for (int i = 0; i < 9; i++) {
        cksum ^= payload[i];
        cksum = (uint8_t)((cksum << 1) | (cksum >> 7));
    }
    payload[9] = cksum;
}

static void stamp_barcode_nv12(
    uint8_t *y_dst,
    size_t y_stride,
    uint8_t *uv_dst,
    size_t uv_stride,
    int32_t w,
    int32_t h,
    uint64_t frame_idx,
    uint64_t wall_unix_us
) {
    if (!y_dst || w < 336 || h < 40) return;
    uint8_t payload[10];
    build_barcode_bytes(frame_idx, wall_unix_us, payload);

    // Solid black bezel (0..336, 0..40) with neutral chroma.
    for (int32_t y = 0; y < 40; y++) {
        memset(y_dst + (size_t)y * y_stride, 0, 336);
    }
    if (uv_dst) {
        for (int32_t y = 0; y < 20; y++) {
            memset(uv_dst + (size_t)y * uv_stride, 128, 336);
        }
    }

    for (int bit = 0; bit < 80; bit++) {
        uint8_t bit_val = (payload[bit >> 3] >> (7 - (bit & 7))) & 1u;
        uint8_t luma = bit_val ? 255u : 0u;
        int row = bit / 40;
        int col = bit % 40;
        int32_t x0 = 8 + col * 8;
        int32_t y0 = 8 + row * 12;
        for (int32_t dy = 0; dy < 12; dy++) {
            memset(y_dst + (size_t)(y0 + dy) * y_stride + x0, luma, 8);
        }
    }
}

static void stamp_barcode_bgra(
    uint8_t *base,
    size_t stride,
    int32_t w,
    int32_t h,
    uint64_t frame_idx,
    uint64_t wall_unix_us
) {
    if (!base || w < 336 || h < 40) return;
    uint8_t payload[10];
    build_barcode_bytes(frame_idx, wall_unix_us, payload);

    const uint32_t px_black = 0xFF000000u;
    const uint32_t px_white = 0xFFFFFFFFu;
    for (int32_t y = 0; y < 40; y++) {
        uint32_t *row = (uint32_t *)(base + (size_t)y * stride);
        for (int32_t x = 0; x < 336; x++) {
            row[x] = px_black;
        }
    }

    for (int bit = 0; bit < 80; bit++) {
        uint8_t bit_val = (payload[bit >> 3] >> (7 - (bit & 7))) & 1u;
        uint32_t px = bit_val ? px_white : px_black;
        int row_i = bit / 40;
        int col_i = bit % 40;
        int32_t x0 = 8 + col_i * 8;
        int32_t y0 = 8 + row_i * 12;
        for (int32_t dy = 0; dy < 12; dy++) {
            uint32_t *row = (uint32_t *)(base + (size_t)(y0 + dy) * stride);
            for (int32_t dx = 0; dx < 8; dx++) {
                row[x0 + dx] = px;
            }
        }
    }

    // 1px alternating magenta/green chroma test patch at (352..416, 8..32) for 4:4:4 verification.
    if (w >= 424 && h >= 40) {
        for (int32_t y = 8; y < 32; y++) {
            uint32_t *row = (uint32_t *)(base + (size_t)y * stride);
            for (int32_t x = 352; x < 416; x++) {
                row[x] = (x & 1) ? 0xFFE040E0u : 0xFF40D040u;
            }
        }
    }
}

VTDemoPoolHandle *vt_demo_pool_create(int32_t width, int32_t height) {
    return vt_demo_pool_create_fmt(width, height, 0);
}

VTDemoPoolHandle *vt_demo_pool_create_fmt(int32_t width, int32_t height, int32_t is_nv12) {
    if (width <= 0 || height <= 0) return NULL;
    VTDemoPoolHandle *h = (VTDemoPoolHandle *)calloc(1, sizeof(VTDemoPoolHandle));
    if (!h) return NULL;
    h->width = width;
    h->height = height;
    h->is_nv12 = is_nv12 ? 1 : 0;
    OSType fmt = h->is_nv12 ? kCVPixelFormatType_420YpCbCr8BiPlanarFullRange : kCVPixelFormatType_32BGRA;
    h->pool = create_iosurface_pool(width, height, fmt);
    if (!h->pool) {
        free(h);
        return NULL;
    }
    if (h->is_nv12) {
        h->base_y = (uint8_t *)malloc((size_t)width * (size_t)height);
        h->base_uv = (uint8_t *)malloc((size_t)width * (size_t)(height / 2));
        if (h->base_y && h->base_uv) {
            for (int32_t y = 0; y < height; y++) {
                uint8_t *yrow = h->base_y + (size_t)y * (size_t)width;
                for (int32_t x = 0; x < width; x++) {
                    uint8_t luma = (uint8_t)(28 + (x * 24) / width + (y * 20) / height);
                    if (y < 44) luma = 38;
                    else if (x < 220) luma = 32;
                    else if (((x % 64) == 0) || ((y % 32) == 0)) luma = 54;
                    if (x >= 250 && x < width - 80 && y >= 64 && y < height - 64) {
                        int line = (y - 64) / 20;
                        int py = (y - 64) % 20;
                        int line_len = 160 + ((line * 97) % 480);
                        if (py >= 5 && py <= 13 && (x - 250) < line_len && ((x / 8) % 5 != 0)) {
                            luma = 205;
                        }
                    }
                    yrow[x] = luma;
                }
            }
            memset(h->base_uv, 128, (size_t)width * (size_t)(height / 2));
        }
        return h;
    }
    h->base_bgra = (uint32_t *)malloc((size_t)width * (size_t)height * sizeof(uint32_t));
    if (h->base_bgra) {
        for (int32_t y = 0; y < height; y++) {
            uint32_t *row = h->base_bgra + (size_t)y * (size_t)width;
            for (int32_t x = 0; x < width; x++) {
                uint8_t r = (uint8_t)(24 + (x * 28) / width);
                uint8_t g = (uint8_t)(26 + (y * 28) / height);
                uint8_t b = 34;
                if (y < 44) {
                    r = 34; g = 36; b = 44;
                } else if (x < 220) {
                    r = 28; g = 30; b = 38;
                } else if (((x % 64) == 0) || ((y % 32) == 0)) {
                    r = 46; g = 50; b = 62;
                }
                if (x >= 250 && x < width - 80 && y >= 64 && y < height - 64) {
                    int line = (y - 64) / 20;
                    int py = (y - 64) % 20;
                    int line_len = 160 + ((line * 97) % 480);
                    if (py >= 5 && py <= 13 && (x - 250) < line_len && ((x / 8) % 5 != 0)) {
                        if ((line % 3) == 0) {
                            r = 130; g = 210; b = 255;
                        } else if ((line % 3) == 1) {
                            r = 220; g = 225; b = 235;
                        } else {
                            r = 165; g = 230; b = 155;
                        }
                    }
                }
                row[x] = (uint32_t)b | ((uint32_t)g << 8) | ((uint32_t)r << 16) | (0xFFu << 24);
            }
        }
    }
    return h;
}

void vt_demo_pool_destroy(VTDemoPoolHandle *pool) {
    if (!pool) return;
    if (pool->pool) {
        CVPixelBufferPoolRelease(pool->pool);
        pool->pool = NULL;
    }
    free(pool->base_bgra);
    pool->base_bgra = NULL;
    free(pool->base_y);
    pool->base_y = NULL;
    free(pool->base_uv);
    pool->base_uv = NULL;
    free(pool);
}

void *vt_demo_pool_next_frame(
    VTDemoPoolHandle *pool,
    uint64_t frame_idx,
    uint64_t wall_unix_us,
    uint32_t *out_gen_us
) {
    if (!pool || !pool->pool) return NULL;
    uint64_t t0_ns = monotonic_now_ns();

    CVPixelBufferRef pb = NULL;
    if (CVPixelBufferPoolCreatePixelBuffer(kCFAllocatorDefault, pool->pool, &pb) != kCVReturnSuccess || pb == NULL) {
        return NULL;
    }

    int32_t w = pool->width;
    int32_t h = pool->height;
    int32_t box_w = w / 5;
    int32_t box_h = h / 5;
    int32_t span_x = (w - box_w - 40 > 1) ? (w - box_w - 40) : 1;
    int32_t span_y = (h - box_h - 90 > 1) ? (h - box_h - 90) : 1;
    int32_t bx = 20 + (int32_t)((frame_idx * 9) % (uint64_t)span_x);
    int32_t by = 56 + (int32_t)((frame_idx * 5) % (uint64_t)span_y);
    int32_t bar_w = (int32_t)(((frame_idx * 16) % (uint64_t)w));

    CVPixelBufferLockBaseAddress(pb, 0);
    if (pool->is_nv12) {
        uint8_t *y_dst = (uint8_t *)CVPixelBufferGetBaseAddressOfPlane(pb, 0);
        size_t y_stride = CVPixelBufferGetBytesPerRowOfPlane(pb, 0);
        uint8_t *uv_dst = (uint8_t *)CVPixelBufferGetBaseAddressOfPlane(pb, 1);
        size_t uv_stride = CVPixelBufferGetBytesPerRowOfPlane(pb, 1);
        if (pool->base_y && y_dst) {
            for (int32_t y = 0; y < h; y++) {
                memcpy(y_dst + (size_t)y * y_stride, pool->base_y + (size_t)y * (size_t)w, (size_t)w);
            }
        }
        if (pool->base_uv && uv_dst) {
            for (int32_t y = 0; y < h / 2; y++) {
                memcpy(uv_dst + (size_t)y * uv_stride, pool->base_uv + (size_t)y * (size_t)w, (size_t)w);
            }
        }
        uint8_t box_y = (uint8_t)(130 + ((frame_idx * 5) & 0x5F));
        uint8_t box_u = (uint8_t)(170 - ((frame_idx * 3) & 0x3F));
        uint8_t box_v = (uint8_t)(110 + ((frame_idx * 7) & 0x4F));
        for (int32_t y = by; y < by + box_h && y < h; y++) {
            uint8_t *row = y_dst + (size_t)y * y_stride;
            memset(row + bx, box_y, (size_t)((bx + box_w <= w) ? box_w : (w - bx)));
            if ((y & 1) == 0 && uv_dst) {
                uint8_t *uvrow = uv_dst + (size_t)(y / 2) * uv_stride;
                for (int32_t x = bx & ~1; x + 1 < bx + box_w && x + 1 < w; x += 2) {
                    uvrow[x] = box_u;
                    uvrow[x + 1] = box_v;
                }
            }
        }
        for (int32_t y = h - 18; y < h - 4 && y >= 0; y++) {
            memset(y_dst + (size_t)y * y_stride, 220, (size_t)bar_w);
        }
        stamp_barcode_nv12(y_dst, y_stride, uv_dst, uv_stride, w, h, frame_idx, wall_unix_us);
    } else {
        uint8_t *base = (uint8_t *)CVPixelBufferGetBaseAddress(pb);
        size_t stride = CVPixelBufferGetBytesPerRow(pb);
        if (pool->base_bgra) {
            size_t row_bytes = (size_t)w * 4;
            if (stride == row_bytes) {
                memcpy(base, pool->base_bgra, row_bytes * (size_t)h);
            } else {
                for (int32_t y = 0; y < h; y++) {
                    memcpy(base + (size_t)y * stride, pool->base_bgra + (size_t)y * (size_t)w, row_bytes);
                }
            }
        }
        uint8_t ar = (uint8_t)(60 + ((frame_idx * 7) & 0x7F));
        uint8_t ag = (uint8_t)(140 + ((frame_idx * 3) & 0x5F));
        uint8_t ab = (uint8_t)(240 - ((frame_idx * 5) & 0x7F));
        uint32_t box_px = (uint32_t)ab | ((uint32_t)ag << 8) | ((uint32_t)ar << 16) | (0xFFu << 24);
        uint32_t border_px = 0xFFFFFFFFu;
        for (int32_t y = by; y < by + box_h && y < h; y++) {
            uint32_t *row = (uint32_t *)(base + (size_t)y * stride);
            int is_edge_y = (y < by + 2 || y >= by + box_h - 2);
            for (int32_t x = bx; x < bx + box_w && x < w; x++) {
                int is_edge_x = (x < bx + 2 || x >= bx + box_w - 2);
                row[x] = (is_edge_x || is_edge_y) ? border_px : box_px;
            }
        }
        uint32_t bar_px = (uint32_t)255 | ((uint32_t)195 << 8) | ((uint32_t)55 << 16) | (0xFFu << 24);
        for (int32_t y = h - 18; y < h - 4 && y >= 0; y++) {
            uint32_t *row = (uint32_t *)(base + (size_t)y * stride);
            for (int32_t x = 0; x < bar_w; x++) {
                row[x] = bar_px;
            }
        }
        stamp_barcode_bgra(base, stride, w, h, frame_idx, wall_unix_us);
    }
    CVPixelBufferUnlockBaseAddress(pb, 0);

    if (out_gen_us) {
        *out_gen_us = (uint32_t)((monotonic_now_ns() - t0_ns) / 1000ULL);
    }
    return (void *)pb;
}
