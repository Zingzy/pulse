#import <Foundation/Foundation.h>
#import <Metal/Metal.h>
#import <CoreVideo/CoreVideo.h>
#import <IOSurface/IOSurface.h>

#include <pthread.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

#include "metal_prep_darwin.h"

static inline uint64_t metal_now_ns(void) {
    return clock_gettime_nsec_np(CLOCK_UPTIME_RAW);
}

static NSString *const kPulseMetalPrepSource = @R"(
#include <metal_stdlib>
using namespace metal;

struct InitParams {
    uint width;
    uint height;
};

struct OverlayParams {
    uint width;
    uint height;
    uint box_x;
    uint box_y;
    uint box_w;
    uint box_h;
    uint old_x;
    uint old_y;
    uint old_w;
    uint old_h;
    uint bar_w;
    uint old_bar_w;
    uint box_r;
    uint box_g;
    uint box_b;
    uint box_y_val;
    uint box_u_val;
    uint box_v_val;
    uint barcode_lo;
    uint barcode_mid;
    uint barcode_hi;
};

static inline float3 rgb_to_ycbcr_709_full(float3 rgb) {
    float y  =  0.2126f * rgb.r + 0.7152f * rgb.g + 0.0722f * rgb.b;
    float cb = -0.114572106f * rgb.r - 0.385427894f * rgb.g + 0.5f * rgb.b + 0.5f;
    float cr =  0.5f * rgb.r - 0.454152908f * rgb.g - 0.045847092f * rgb.b + 0.5f;
    return clamp(float3(y, cb, cr), 0.0f, 1.0f);
}

static inline float3 static_desktop_rgb(uint x, uint y, uint width, uint height) {
    float r = (24.0f + float((x * 28u) / width)) / 255.0f;
    float g = (26.0f + float((y * 28u) / height)) / 255.0f;
    float b = 34.0f / 255.0f;
    if (y < 44u) {
        r = 34.0f / 255.0f; g = 36.0f / 255.0f; b = 44.0f / 255.0f;
    } else if (x < 220u) {
        r = 28.0f / 255.0f; g = 30.0f / 255.0f; b = 38.0f / 255.0f;
    } else if ((x & 63u) == 0u || (y & 31u) == 0u) {
        r = 46.0f / 255.0f; g = 50.0f / 255.0f; b = 62.0f / 255.0f;
    }
    if (x >= 250u && x + 80u < width && y >= 64u && y + 64u < height) {
        uint dy = y - 64u;
        uint line = dy / 20u;
        uint py = dy - line * 20u;
        uint line_len = 160u + ((line * 97u) % 480u);
        if (py >= 5u && py <= 13u && (x - 250u) < line_len && (((x >> 3) % 5u) != 0u)) {
            uint m = line % 3u;
            if (m == 0u) {
                r = 130.0f / 255.0f; g = 210.0f / 255.0f; b = 1.0f;
            } else if (m == 1u) {
                r = 220.0f / 255.0f; g = 225.0f / 255.0f; b = 235.0f / 255.0f;
            } else {
                r = 165.0f / 255.0f; g = 230.0f / 255.0f; b = 155.0f / 255.0f;
            }
        }
    }
    // 1px alternating magenta/green chroma test patch at (352..416, 8..32) for 4:4:4 verification.
    if (width >= 424u && height >= 40u && x >= 352u && x < 416u && y >= 8u && y < 32u) {
        if ((x & 1u) != 0u) {
            r = 224.0f / 255.0f; g = 64.0f / 255.0f; b = 224.0f / 255.0f;
        } else {
            r = 64.0f / 255.0f; g = 208.0f / 255.0f; b = 64.0f / 255.0f;
        }
    }
    return float3(r, g, b);
}

static inline float barcode_luma(uint x, uint y, constant OverlayParams &p) {
    if (x >= 8u && x < 328u && y >= 8u && y < 32u) {
        uint col = (x - 8u) >> 3;
        uint row = (y - 8u) / 12u;
        uint bit = row * 40u + col;
        uint bit_val = 0u;
        if (bit < 32u) {
            bit_val = (p.barcode_lo >> (31u - bit)) & 1u;
        } else if (bit < 64u) {
            bit_val = (p.barcode_mid >> (63u - bit)) & 1u;
        } else {
            bit_val = (p.barcode_hi >> (31u - (bit - 64u))) & 1u;
        }
        return bit_val ? 1.0f : 0.0f;
    }
    return 0.0f;
}

// ---------- 444f (bi-planar 8-bit full-range Y + CbCr) ----------

kernel void init_static_444f(
    texture2d<float, access::write> texY  [[texture(0)]],
    texture2d<float, access::write> texUV [[texture(1)]],
    constant InitParams &p                [[buffer(0)]],
    uint2 gid                             [[thread_position_in_grid]]
) {
    if (gid.x >= p.width || gid.y >= p.height) return;
    float3 yuv = rgb_to_ycbcr_709_full(static_desktop_rgb(gid.x, gid.y, p.width, p.height));
    texY.write(float4(yuv.x, 0.0f, 0.0f, 1.0f), gid);
    texUV.write(float4(yuv.y, yuv.z, 0.0f, 1.0f), gid);
}

kernel void restore_rect_444f(
    texture2d<float, access::read>  srcY  [[texture(0)]],
    texture2d<float, access::read>  srcUV [[texture(1)]],
    texture2d<float, access::write> dstY  [[texture(2)]],
    texture2d<float, access::write> dstUV [[texture(3)]],
    constant OverlayParams &p             [[buffer(0)]],
    uint2 gid                             [[thread_position_in_grid]]
) {
    if (gid.x >= p.old_w || gid.y >= p.old_h) return;
    uint2 pos = uint2(p.old_x + gid.x, p.old_y + gid.y);
    if (pos.x >= p.width || pos.y >= p.height) return;
    dstY.write(srcY.read(pos), pos);
    dstUV.write(srcUV.read(pos), pos);
}

kernel void overlay_box_444f(
    texture2d<float, access::write> dstY  [[texture(2)]],
    texture2d<float, access::write> dstUV [[texture(3)]],
    constant OverlayParams &p             [[buffer(0)]],
    uint2 gid                             [[thread_position_in_grid]]
) {
    if (gid.x >= p.box_w || gid.y >= p.box_h) return;
    uint2 pos = uint2(p.box_x + gid.x, p.box_y + gid.y);
    if (pos.x >= p.width || pos.y >= p.height) return;
    bool edge = (gid.x < 2u) || (gid.x + 2u >= p.box_w) || (gid.y < 2u) || (gid.y + 2u >= p.box_h);
    if (edge) {
        dstY.write(float4(1.0f, 0.0f, 0.0f, 1.0f), pos);
        dstUV.write(float4(0.5f, 0.5f, 0.0f, 1.0f), pos);
    } else {
        dstY.write(float4(float(p.box_y_val) / 255.0f, 0.0f, 0.0f, 1.0f), pos);
        dstUV.write(float4(float(p.box_u_val) / 255.0f, float(p.box_v_val) / 255.0f, 0.0f, 1.0f), pos);
    }
}

kernel void overlay_barcode_bar_444f(
    texture2d<float, access::read>  srcY  [[texture(0)]],
    texture2d<float, access::read>  srcUV [[texture(1)]],
    texture2d<float, access::write> dstY  [[texture(2)]],
    texture2d<float, access::write> dstUV [[texture(3)]],
    constant OverlayParams &p             [[buffer(0)]],
    uint2 gid                             [[thread_position_in_grid]]
) {
    if (gid.y < 40u) {
        if (gid.x >= 336u || gid.x >= p.width || gid.y >= p.height) return;
        float luma = barcode_luma(gid.x, gid.y, p);
        dstY.write(float4(luma, 0.0f, 0.0f, 1.0f), gid);
        dstUV.write(float4(0.5f, 0.5f, 0.0f, 1.0f), gid);
    } else {
        if (p.height < 18u) return;
        uint by = p.height - 18u + (gid.y - 40u);
        uint max_bar = max(p.bar_w, p.old_bar_w);
        if (gid.x >= max_bar || gid.x >= p.width || by >= p.height) return;
        uint2 pos = uint2(gid.x, by);
        if (gid.x < p.bar_w) {
            dstY.write(float4(0.665f, 0.0f, 0.0f, 1.0f), pos);
            dstUV.write(float4(0.684f, 0.341f, 0.0f, 1.0f), pos);
        } else {
            dstY.write(srcY.read(pos), pos);
            dstUV.write(srcUV.read(pos), pos);
        }
    }
}

// ---------- 420f (bi-planar 8-bit full-range NV12) ----------

kernel void init_static_420f(
    texture2d<float, access::write> texY  [[texture(0)]],
    texture2d<float, access::write> texUV [[texture(1)]],
    constant InitParams &p                [[buffer(0)]],
    uint2 gid                             [[thread_position_in_grid]]
) {
    if (gid.x >= p.width || gid.y >= p.height) return;
    float3 yuv = rgb_to_ycbcr_709_full(static_desktop_rgb(gid.x, gid.y, p.width, p.height));
    texY.write(float4(yuv.x, 0.0f, 0.0f, 1.0f), gid);
    if (((gid.x | gid.y) & 1u) == 0u) {
        texUV.write(float4(yuv.y, yuv.z, 0.0f, 1.0f), gid >> 1);
    }
}

kernel void restore_rect_420f(
    texture2d<float, access::read>  srcY  [[texture(0)]],
    texture2d<float, access::read>  srcUV [[texture(1)]],
    texture2d<float, access::write> dstY  [[texture(2)]],
    texture2d<float, access::write> dstUV [[texture(3)]],
    constant OverlayParams &p             [[buffer(0)]],
    uint2 gid                             [[thread_position_in_grid]]
) {
    if (gid.x >= p.old_w || gid.y >= p.old_h) return;
    uint2 pos = uint2(p.old_x + gid.x, p.old_y + gid.y);
    if (pos.x >= p.width || pos.y >= p.height) return;
    dstY.write(srcY.read(pos), pos);
    uint2 uvPos = pos >> 1;
    dstUV.write(srcUV.read(uvPos), uvPos);
}

kernel void overlay_box_420f(
    texture2d<float, access::write> dstY  [[texture(2)]],
    texture2d<float, access::write> dstUV [[texture(3)]],
    constant OverlayParams &p             [[buffer(0)]],
    uint2 gid                             [[thread_position_in_grid]]
) {
    if (gid.x >= p.box_w || gid.y >= p.box_h) return;
    uint2 pos = uint2(p.box_x + gid.x, p.box_y + gid.y);
    if (pos.x >= p.width || pos.y >= p.height) return;
    bool edge = (gid.x < 2u) || (gid.x + 2u >= p.box_w) || (gid.y < 2u) || (gid.y + 2u >= p.box_h);
    if (edge) {
        dstY.write(float4(1.0f, 0.0f, 0.0f, 1.0f), pos);
        if (((pos.x | pos.y) & 1u) == 0u) {
            dstUV.write(float4(0.5f, 0.5f, 0.0f, 1.0f), pos >> 1);
        }
    } else {
        dstY.write(float4(float(p.box_y_val) / 255.0f, 0.0f, 0.0f, 1.0f), pos);
        if (((pos.x | pos.y) & 1u) == 0u) {
            dstUV.write(float4(float(p.box_u_val) / 255.0f, float(p.box_v_val) / 255.0f, 0.0f, 1.0f), pos >> 1);
        }
    }
}

kernel void overlay_barcode_bar_420f(
    texture2d<float, access::read>  srcY  [[texture(0)]],
    texture2d<float, access::read>  srcUV [[texture(1)]],
    texture2d<float, access::write> dstY  [[texture(2)]],
    texture2d<float, access::write> dstUV [[texture(3)]],
    constant OverlayParams &p             [[buffer(0)]],
    uint2 gid                             [[thread_position_in_grid]]
) {
    if (gid.y < 40u) {
        if (gid.x >= 336u || gid.x >= p.width || gid.y >= p.height) return;
        float luma = barcode_luma(gid.x, gid.y, p);
        dstY.write(float4(luma, 0.0f, 0.0f, 1.0f), gid);
        if (((gid.x | gid.y) & 1u) == 0u) {
            dstUV.write(float4(0.5f, 0.5f, 0.0f, 1.0f), gid >> 1);
        }
    } else {
        if (p.height < 18u) return;
        uint by = p.height - 18u + (gid.y - 40u);
        uint max_bar = max(p.bar_w, p.old_bar_w);
        if (gid.x >= max_bar || gid.x >= p.width || by >= p.height) return;
        uint2 pos = uint2(gid.x, by);
        if (gid.x < p.bar_w) {
            dstY.write(float4(0.665f, 0.0f, 0.0f, 1.0f), pos);
            if (((pos.x | pos.y) & 1u) == 0u) {
                dstUV.write(float4(0.684f, 0.341f, 0.0f, 1.0f), pos >> 1);
            }
        } else {
            dstY.write(srcY.read(pos), pos);
            if (((pos.x | pos.y) & 1u) == 0u) {
                dstUV.write(srcUV.read(pos >> 1), pos >> 1);
            }
        }
    }
}

// ---------- 32BGRA ----------

kernel void init_static_bgra(
    texture2d<float, access::write> texBGRA [[texture(0)]],
    constant InitParams &p                  [[buffer(0)]],
    uint2 gid                               [[thread_position_in_grid]]
) {
    if (gid.x >= p.width || gid.y >= p.height) return;
    float3 rgb = static_desktop_rgb(gid.x, gid.y, p.width, p.height);
    texBGRA.write(float4(rgb.r, rgb.g, rgb.b, 1.0f), gid);
}

kernel void restore_rect_bgra(
    texture2d<float, access::read>  srcBGRA [[texture(0)]],
    texture2d<float, access::write> dstBGRA [[texture(2)]],
    constant OverlayParams &p               [[buffer(0)]],
    uint2 gid                               [[thread_position_in_grid]]
) {
    if (gid.x >= p.old_w || gid.y >= p.old_h) return;
    uint2 pos = uint2(p.old_x + gid.x, p.old_y + gid.y);
    if (pos.x >= p.width || pos.y >= p.height) return;
    dstBGRA.write(srcBGRA.read(pos), pos);
}

kernel void overlay_box_bgra(
    texture2d<float, access::write> dstBGRA [[texture(2)]],
    constant OverlayParams &p               [[buffer(0)]],
    uint2 gid                               [[thread_position_in_grid]]
) {
    if (gid.x >= p.box_w || gid.y >= p.box_h) return;
    uint2 pos = uint2(p.box_x + gid.x, p.box_y + gid.y);
    if (pos.x >= p.width || pos.y >= p.height) return;
    bool edge = (gid.x < 2u) || (gid.x + 2u >= p.box_w) || (gid.y < 2u) || (gid.y + 2u >= p.box_h);
    if (edge) {
        dstBGRA.write(float4(1.0f, 1.0f, 1.0f, 1.0f), pos);
    } else {
        dstBGRA.write(float4(float(p.box_r)/255.0f, float(p.box_g)/255.0f, float(p.box_b)/255.0f, 1.0f), pos);
    }
}

kernel void overlay_barcode_bar_bgra(
    texture2d<float, access::read>  srcBGRA [[texture(0)]],
    texture2d<float, access::write> dstBGRA [[texture(2)]],
    constant OverlayParams &p               [[buffer(0)]],
    uint2 gid                               [[thread_position_in_grid]]
) {
    if (gid.y < 40u) {
        if (gid.x >= 336u || gid.x >= p.width || gid.y >= p.height) return;
        float v = barcode_luma(gid.x, gid.y, p);
        dstBGRA.write(float4(v, v, v, 1.0f), gid);
    } else {
        if (p.height < 18u) return;
        uint by = p.height - 18u + (gid.y - 40u);
        uint max_bar = max(p.bar_w, p.old_bar_w);
        if (gid.x >= max_bar || gid.x >= p.width || by >= p.height) return;
        uint2 pos = uint2(gid.x, by);
        if (gid.x < p.bar_w) {
            dstBGRA.write(float4(55.0f/255.0f, 195.0f/255.0f, 1.0f, 1.0f), pos);
        } else {
            dstBGRA.write(srcBGRA.read(pos), pos);
        }
    }
}

// ---------- GPU Scaler & CSC (BGRA / 444f / 420f -> 444f or 420f) ----------

struct ScaleParams {
    uint dst_w;
    uint dst_h;
};

kernel void csc_bgra_to_444f(
    texture2d<half, access::read>  srcBGRA [[texture(0)]],
    texture2d<half, access::write> dstY    [[texture(1)]],
    texture2d<half, access::write> dstUV   [[texture(2)]],
    constant ScaleParams &p                [[buffer(0)]],
    uint2 gid                              [[thread_position_in_grid]]
) {
    uint x0 = gid.x * 4u;
    uint y = gid.y;
    if (x0 >= p.dst_w || y >= p.dst_h) return;
    uint lim = min(4u, p.dst_w - x0);
    for (uint i = 0u; i < lim; i++) {
        uint2 pos = uint2(x0 + i, y);
        half3 rgb = srcBGRA.read(pos).rgb;
        half ly = clamp(half(0.2126h) * rgb.r + half(0.7152h) * rgb.g + half(0.0722h) * rgb.b, 0.0h, 1.0h);
        half cb = clamp(half(-0.114572106h) * rgb.r + half(-0.385427894h) * rgb.g + half(0.5h) * rgb.b + half(0.5h), 0.0h, 1.0h);
        half cr = clamp(half(0.5h) * rgb.r + half(-0.454152908h) * rgb.g + half(-0.045847092h) * rgb.b + half(0.5h), 0.0h, 1.0h);
        dstY.write(half4(ly, 0.0h, 0.0h, 1.0h), pos);
        dstUV.write(half4(cb, cr, 0.0h, 1.0h), pos);
    }
}

kernel void scale_bgra_to_444f(
    texture2d<float, access::sample> srcBGRA [[texture(0)]],
    texture2d<float, access::write>  dstY    [[texture(1)]],
    texture2d<float, access::write>  dstUV   [[texture(2)]],
    constant ScaleParams &p                  [[buffer(0)]],
    uint2 gid                                [[thread_position_in_grid]]
) {
    if (gid.x >= p.dst_w || gid.y >= p.dst_h) return;
    constexpr sampler s(coord::normalized, filter::linear, address::clamp_to_edge);
    float2 uv = (float2(gid) + 0.5f) / float2(float(p.dst_w), float(p.dst_h));
    float4 rgba = srcBGRA.sample(s, uv);
    float3 yuv = rgb_to_ycbcr_709_full(rgba.rgb);
    dstY.write(float4(yuv.x, 0.0f, 0.0f, 1.0f), gid);
    dstUV.write(float4(yuv.y, yuv.z, 0.0f, 1.0f), gid);
}

kernel void scale_bgra_to_420f(
    texture2d<float, access::sample> srcBGRA [[texture(0)]],
    texture2d<float, access::write>  dstY    [[texture(1)]],
    texture2d<float, access::write>  dstUV   [[texture(2)]],
    constant ScaleParams &p                  [[buffer(0)]],
    uint2 gid                                [[thread_position_in_grid]]
) {
    if (gid.x >= p.dst_w || gid.y >= p.dst_h) return;
    constexpr sampler s(coord::normalized, filter::linear, address::clamp_to_edge);
    float2 uv = (float2(gid) + 0.5f) / float2(float(p.dst_w), float(p.dst_h));
    float4 rgba = srcBGRA.sample(s, uv);
    float3 yuv = rgb_to_ycbcr_709_full(rgba.rgb);
    dstY.write(float4(yuv.x, 0.0f, 0.0f, 1.0f), gid);
    if (((gid.x | gid.y) & 1u) == 0u) {
        dstUV.write(float4(yuv.y, yuv.z, 0.0f, 1.0f), gid >> 1);
    }
}

kernel void scale_biplanar_to_444f(
    texture2d<float, access::sample> srcY  [[texture(0)]],
    texture2d<float, access::sample> srcUV [[texture(1)]],
    texture2d<float, access::write>  dstY  [[texture(2)]],
    texture2d<float, access::write>  dstUV [[texture(3)]],
    constant ScaleParams &p                [[buffer(0)]],
    uint2 gid                              [[thread_position_in_grid]]
) {
    if (gid.x >= p.dst_w || gid.y >= p.dst_h) return;
    constexpr sampler s(coord::normalized, filter::linear, address::clamp_to_edge);
    float2 uv = (float2(gid) + 0.5f) / float2(float(p.dst_w), float(p.dst_h));
    float y = srcY.sample(s, uv).r;
    float2 c = srcUV.sample(s, uv).rg;
    dstY.write(float4(y, 0.0f, 0.0f, 1.0f), gid);
    dstUV.write(float4(c.x, c.y, 0.0f, 1.0f), gid);
}

kernel void scale_biplanar_to_420f(
    texture2d<float, access::sample> srcY  [[texture(0)]],
    texture2d<float, access::sample> srcUV [[texture(1)]],
    texture2d<float, access::write>  dstY  [[texture(2)]],
    texture2d<float, access::write>  dstUV [[texture(3)]],
    constant ScaleParams &p                [[buffer(0)]],
    uint2 gid                              [[thread_position_in_grid]]
) {
    if (gid.x >= p.dst_w || gid.y >= p.dst_h) return;
    constexpr sampler s(coord::normalized, filter::linear, address::clamp_to_edge);
    float2 uv = (float2(gid) + 0.5f) / float2(float(p.dst_w), float(p.dst_h));
    float y = srcY.sample(s, uv).r;
    dstY.write(float4(y, 0.0f, 0.0f, 1.0f), gid);
    if (((gid.x | gid.y) & 1u) == 0u) {
        float2 c = srcUV.sample(s, uv).rg;
        dstUV.write(float4(c.x, c.y, 0.0f, 1.0f), gid >> 1);
    }
}
)";

typedef struct {
    uint32_t width;
    uint32_t height;
} MetalInitParams;

typedef struct {
    uint32_t width;
    uint32_t height;
    uint32_t box_x;
    uint32_t box_y;
    uint32_t box_w;
    uint32_t box_h;
    uint32_t old_x;
    uint32_t old_y;
    uint32_t old_w;
    uint32_t old_h;
    uint32_t bar_w;
    uint32_t old_bar_w;
    uint32_t box_r;
    uint32_t box_g;
    uint32_t box_b;
    uint32_t box_y_val;
    uint32_t box_u_val;
    uint32_t box_v_val;
    uint32_t barcode_lo;
    uint32_t barcode_mid;
    uint32_t barcode_hi;
} MetalOverlayParams;

typedef struct {
    uint32_t dst_w;
    uint32_t dst_h;
} MetalScaleParams;

// Shared Metal device + compiled shader library (initialized once, thread-safe).
static pthread_mutex_t g_metal_mu = PTHREAD_MUTEX_INITIALIZER;
static id<MTLDevice> g_metal_dev = nil;
static id<MTLLibrary> g_metal_lib = nil;
static char g_metal_dev_name[128] = {0};
static int32_t g_metal_init_done = 0;

static int metal_ensure_shared(void) {
    pthread_mutex_lock(&g_metal_mu);
    if (!g_metal_init_done) {
        g_metal_init_done = 1;
        @autoreleasepool {
            id<MTLDevice> dev = MTLCreateSystemDefaultDevice();
            if (dev != nil) {
                NSError *err = nil;
                id<MTLLibrary> lib = [dev newLibraryWithSource:kPulseMetalPrepSource options:nil error:&err];
                if (lib != nil) {
                    g_metal_dev = dev; // retained (+1 from MTLCreateSystemDefaultDevice)
                    g_metal_lib = lib; // retained (+1 from newLibraryWithSource)
                    const char *nm = [[dev name] UTF8String];
                    if (nm) {
                        snprintf(g_metal_dev_name, sizeof(g_metal_dev_name), "%s", nm);
                    }
                } else {
                    [dev release];
                }
            }
        }
    }
    int ok = (g_metal_dev != nil && g_metal_lib != nil) ? 1 : 0;
    pthread_mutex_unlock(&g_metal_mu);
    return ok;
}

int32_t metal_prep_available(void) {
    return metal_ensure_shared();
}

const char *metal_prep_device_name(void) {
    metal_ensure_shared();
    return g_metal_dev_name;
}

static void attach_rec709(CVPixelBufferRef pb) {
    CVBufferSetAttachment(pb, kCVImageBufferColorPrimariesKey, kCVImageBufferColorPrimaries_ITU_R_709_2, kCVAttachmentMode_ShouldPropagate);
    CVBufferSetAttachment(pb, kCVImageBufferTransferFunctionKey, kCVImageBufferTransferFunction_ITU_R_709_2, kCVAttachmentMode_ShouldPropagate);
    CVBufferSetAttachment(pb, kCVImageBufferYCbCrMatrixKey, kCVImageBufferYCbCrMatrix_ITU_R_709_2, kCVAttachmentMode_ShouldPropagate);
}

static CVPixelBufferPoolRef create_metal_iosurface_pool(int32_t width, int32_t height, OSType fmt) {
    int32_t align = 64;
    CFMutableDictionaryRef attrs = CFDictionaryCreateMutable(
        kCFAllocatorDefault, 6, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks
    );
    if (!attrs) return NULL;
    CFNumberRef cf_fmt = CFNumberCreate(kCFAllocatorDefault, kCFNumberSInt32Type, &fmt);
    CFNumberRef cf_w = CFNumberCreate(kCFAllocatorDefault, kCFNumberSInt32Type, &width);
    CFNumberRef cf_h = CFNumberCreate(kCFAllocatorDefault, kCFNumberSInt32Type, &height);
    CFNumberRef cf_align = CFNumberCreate(kCFAllocatorDefault, kCFNumberSInt32Type, &align);
    CFDictionaryRef io = CFDictionaryCreate(
        kCFAllocatorDefault, NULL, NULL, 0, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks
    );
    CFDictionarySetValue(attrs, kCVPixelBufferPixelFormatTypeKey, cf_fmt);
    CFDictionarySetValue(attrs, kCVPixelBufferWidthKey, cf_w);
    CFDictionarySetValue(attrs, kCVPixelBufferHeightKey, cf_h);
    CFDictionarySetValue(attrs, kCVPixelBufferBytesPerRowAlignmentKey, cf_align);
    CFDictionarySetValue(attrs, kCVPixelBufferIOSurfacePropertiesKey, io);
    CFDictionarySetValue(attrs, kCVPixelBufferMetalCompatibilityKey, kCFBooleanTrue);

    CVPixelBufferPoolRef pool = NULL;
    CVPixelBufferPoolCreate(kCFAllocatorDefault, NULL, attrs, &pool);

    CFRelease(cf_fmt);
    CFRelease(cf_w);
    CFRelease(cf_h);
    CFRelease(cf_align);
    CFRelease(io);
    CFRelease(attrs);
    return pool;
}

static void build_barcode_u32(
    uint64_t frame_idx,
    uint64_t wall_unix_us,
    uint32_t *out_lo,
    uint32_t *out_mid,
    uint32_t *out_hi
) {
    uint8_t payload[10];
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

    *out_lo = ((uint32_t)payload[0] << 24) | ((uint32_t)payload[1] << 16) |
              ((uint32_t)payload[2] << 8) | (uint32_t)payload[3];
    *out_mid = ((uint32_t)payload[4] << 24) | ((uint32_t)payload[5] << 16) |
               ((uint32_t)payload[6] << 8) | (uint32_t)payload[7];
    *out_hi = ((uint32_t)payload[8] << 24) | ((uint32_t)payload[9] << 16);
}

static id<MTLComputePipelineState> make_pso(NSString *name) {
    id<MTLFunction> fn = [g_metal_lib newFunctionWithName:name];
    if (!fn) return nil;
    NSError *err = nil;
    id<MTLComputePipelineState> pso = [g_metal_dev newComputePipelineStateWithFunction:fn error:&err];
    [fn release];
    return pso;
}

#define METAL_DEMO_MAX_SLOTS 32

typedef struct {
    IOSurfaceID sid;
    id<MTLTexture> tex0;
    id<MTLTexture> tex1;
    uint32_t old_x;
    uint32_t old_y;
    uint32_t old_w;
    uint32_t old_h;
    uint32_t old_bar_w;
} MetalSurfaceSlot;

struct MetalDemoPoolHandle {
    pthread_mutex_t mu;
    int32_t width;
    int32_t height;
    int32_t fmt_mode;
    CVPixelBufferPoolRef pool;
    id<MTLCommandQueue> queue;
    id<MTLComputePipelineState> pso_init;
    id<MTLComputePipelineState> pso_restore;
    id<MTLComputePipelineState> pso_box;
    id<MTLComputePipelineState> pso_bar;
    id<MTLTexture> static0;
    id<MTLTexture> static1;
    MTLTextureDescriptor *desc0;
    MTLTextureDescriptor *desc1;
    MetalSurfaceSlot slots[METAL_DEMO_MAX_SLOTS];
    int32_t slot_count;
};

MetalDemoPoolHandle *metal_demo_pool_create(int32_t width, int32_t height, int32_t fmt_mode) {
    if (width <= 0 || height <= 0) return NULL;
    if (!metal_ensure_shared()) return NULL;

    @autoreleasepool {
        MetalDemoPoolHandle *h = (MetalDemoPoolHandle *)calloc(1, sizeof(MetalDemoPoolHandle));
        if (!h) return NULL;
        pthread_mutex_init(&h->mu, NULL);
        h->width = width;
        h->height = height;
        h->fmt_mode = fmt_mode;

        OSType cv_fmt = kCVPixelFormatType_32BGRA;
        NSString *initName = @"init_static_bgra";
        NSString *restName = @"restore_rect_bgra";
        NSString *boxName = @"overlay_box_bgra";
        NSString *barName = @"overlay_barcode_bar_bgra";
        if (fmt_mode == METAL_DEMO_FMT_444F) {
            cv_fmt = kCVPixelFormatType_444YpCbCr8BiPlanarFullRange;
            initName = @"init_static_444f";
            restName = @"restore_rect_444f";
            boxName = @"overlay_box_444f";
            barName = @"overlay_barcode_bar_444f";
        } else if (fmt_mode == METAL_DEMO_FMT_420F) {
            cv_fmt = kCVPixelFormatType_420YpCbCr8BiPlanarFullRange;
            initName = @"init_static_420f";
            restName = @"restore_rect_420f";
            boxName = @"overlay_box_420f";
            barName = @"overlay_barcode_bar_420f";
        }

        h->pool = create_metal_iosurface_pool(width, height, cv_fmt);
        h->queue = [g_metal_dev newCommandQueue];
        h->pso_init = make_pso(initName);
        h->pso_restore = make_pso(restName);
        h->pso_box = make_pso(boxName);
        h->pso_bar = make_pso(barName);

        if (!h->pool || !h->queue || !h->pso_init || !h->pso_restore || !h->pso_box || !h->pso_bar) {
            metal_demo_pool_destroy(h);
            return NULL;
        }

        if (fmt_mode == METAL_DEMO_FMT_BGRA) {
            MTLTextureDescriptor *st0 = [MTLTextureDescriptor texture2DDescriptorWithPixelFormat:MTLPixelFormatBGRA8Unorm
                                                                                           width:(NSUInteger)width
                                                                                          height:(NSUInteger)height
                                                                                       mipmapped:NO];
            st0.storageMode = MTLStorageModePrivate;
            st0.usage = MTLTextureUsageShaderWrite | MTLTextureUsageShaderRead;
            h->static0 = [g_metal_dev newTextureWithDescriptor:st0];

            h->desc0 = [[MTLTextureDescriptor texture2DDescriptorWithPixelFormat:MTLPixelFormatBGRA8Unorm
                                                                           width:(NSUInteger)width
                                                                          height:(NSUInteger)height
                                                                       mipmapped:NO] retain];
            h->desc0.usage = MTLTextureUsageShaderWrite | MTLTextureUsageShaderRead;
        } else {
            NSUInteger uvW = (fmt_mode == METAL_DEMO_FMT_420F) ? (NSUInteger)((width + 1) / 2) : (NSUInteger)width;
            NSUInteger uvH = (fmt_mode == METAL_DEMO_FMT_420F) ? (NSUInteger)((height + 1) / 2) : (NSUInteger)height;

            MTLTextureDescriptor *st0 = [MTLTextureDescriptor texture2DDescriptorWithPixelFormat:MTLPixelFormatR8Unorm
                                                                                           width:(NSUInteger)width
                                                                                          height:(NSUInteger)height
                                                                                       mipmapped:NO];
            st0.storageMode = MTLStorageModePrivate;
            st0.usage = MTLTextureUsageShaderWrite | MTLTextureUsageShaderRead;
            h->static0 = [g_metal_dev newTextureWithDescriptor:st0];

            MTLTextureDescriptor *st1 = [MTLTextureDescriptor texture2DDescriptorWithPixelFormat:MTLPixelFormatRG8Unorm
                                                                                           width:uvW
                                                                                          height:uvH
                                                                                       mipmapped:NO];
            st1.storageMode = MTLStorageModePrivate;
            st1.usage = MTLTextureUsageShaderWrite | MTLTextureUsageShaderRead;
            h->static1 = [g_metal_dev newTextureWithDescriptor:st1];

            h->desc0 = [[MTLTextureDescriptor texture2DDescriptorWithPixelFormat:MTLPixelFormatR8Unorm
                                                                           width:(NSUInteger)width
                                                                          height:(NSUInteger)height
                                                                       mipmapped:NO] retain];
            h->desc0.usage = MTLTextureUsageShaderWrite | MTLTextureUsageShaderRead;

            h->desc1 = [[MTLTextureDescriptor texture2DDescriptorWithPixelFormat:MTLPixelFormatRG8Unorm
                                                                           width:uvW
                                                                          height:uvH
                                                                       mipmapped:NO] retain];
            h->desc1.usage = MTLTextureUsageShaderWrite | MTLTextureUsageShaderRead;
        }

        if (!h->static0 || (fmt_mode != METAL_DEMO_FMT_BGRA && !h->static1)) {
            metal_demo_pool_destroy(h);
            return NULL;
        }

        // Pre-bake static desktop + 1px chroma test patch once on GPU.
        id<MTLCommandBuffer> cbuf = [h->queue commandBuffer];
        id<MTLComputeCommandEncoder> ce = [cbuf computeCommandEncoder];
        MetalInitParams ip = { (uint32_t)width, (uint32_t)height };
        [ce setComputePipelineState:h->pso_init];
        [ce setTexture:h->static0 atIndex:0];
        if (h->static1 != nil) {
            [ce setTexture:h->static1 atIndex:1];
        }
        [ce setBytes:&ip length:sizeof(ip) atIndex:0];
        [ce dispatchThreadgroups:MTLSizeMake((NSUInteger)((width + 15) / 16), (NSUInteger)((height + 15) / 16), 1)
           threadsPerThreadgroup:MTLSizeMake(16, 16, 1)];
        [ce endEncoding];
        [cbuf commit];
        [cbuf waitUntilCompleted];
        return h;
    }
}

void metal_demo_pool_destroy(MetalDemoPoolHandle *pool) {
    if (!pool) return;
    @autoreleasepool {
        pthread_mutex_lock(&pool->mu);
        for (int32_t i = 0; i < pool->slot_count; i++) {
            [pool->slots[i].tex0 release];
            [pool->slots[i].tex1 release];
            pool->slots[i].tex0 = nil;
            pool->slots[i].tex1 = nil;
        }
        pool->slot_count = 0;
        if (pool->pool) {
            CVPixelBufferPoolRelease(pool->pool);
            pool->pool = NULL;
        }
        [pool->desc0 release];
        [pool->desc1 release];
        [pool->static0 release];
        [pool->static1 release];
        [pool->pso_init release];
        [pool->pso_restore release];
        [pool->pso_box release];
        [pool->pso_bar release];
        [pool->queue release];
        pthread_mutex_unlock(&pool->mu);
        pthread_mutex_destroy(&pool->mu);
        free(pool);
    }
}

void *metal_demo_pool_next_frame(
    MetalDemoPoolHandle *pool,
    uint64_t frame_idx,
    uint64_t wall_unix_us,
    uint32_t *out_gen_us,
    uint32_t *out_gpu_us
) {
    if (!pool || !pool->pool) return NULL;
    uint64_t t0_ns = metal_now_ns();
    CVPixelBufferRef pb = NULL;

    @autoreleasepool {
        pthread_mutex_lock(&pool->mu);
        if (CVPixelBufferPoolCreatePixelBuffer(kCFAllocatorDefault, pool->pool, &pb) != kCVReturnSuccess || pb == NULL) {
            pthread_mutex_unlock(&pool->mu);
            return NULL;
        }

        int32_t w = pool->width;
        int32_t h = pool->height;
        int32_t is_biplanar = (pool->fmt_mode != METAL_DEMO_FMT_BGRA);

        IOSurfaceRef surf = CVPixelBufferGetIOSurface(pb);
        IOSurfaceID sid = surf ? IOSurfaceGetID(surf) : 0;

        MetalSurfaceSlot *sl = NULL;
        int fresh = 0;
        if (sid != 0) {
            for (int32_t i = 0; i < pool->slot_count; i++) {
                if (pool->slots[i].sid == sid) {
                    sl = &pool->slots[i];
                    break;
                }
            }
        }

        id<MTLTexture> dst0 = nil;
        id<MTLTexture> dst1 = nil;
        int transient_tex = 0;

        if (sl != NULL) {
            dst0 = sl->tex0;
            dst1 = sl->tex1;
        } else if (surf != NULL) {
            dst0 = [g_metal_dev newTextureWithDescriptor:pool->desc0 iosurface:surf plane:0];
            if (is_biplanar) {
                dst1 = [g_metal_dev newTextureWithDescriptor:pool->desc1 iosurface:surf plane:1];
            }
            attach_rec709(pb);
            fresh = 1;
            if (sid != 0 && pool->slot_count < METAL_DEMO_MAX_SLOTS && dst0 != nil && (!is_biplanar || dst1 != nil)) {
                sl = &pool->slots[pool->slot_count++];
                sl->sid = sid;
                sl->tex0 = dst0;
                sl->tex1 = dst1;
                sl->old_x = 0;
                sl->old_y = 0;
                sl->old_w = 0;
                sl->old_h = 0;
                sl->old_bar_w = 0;
            } else {
                transient_tex = 1;
            }
        }

        if (!dst0 || (is_biplanar && !dst1)) {
            if (transient_tex) {
                [dst0 release];
                [dst1 release];
            }
            CVPixelBufferRelease(pb);
            pthread_mutex_unlock(&pool->mu);
            return NULL;
        }

        int32_t box_w = w / 5;
        int32_t box_h = h / 5;
        int32_t span_x = (w - box_w - 40 > 1) ? (w - box_w - 40) : 1;
        int32_t span_y = (h - box_h - 90 > 1) ? (h - box_h - 90) : 1;
        int32_t bx = 20 + (int32_t)((frame_idx * 9) % (uint64_t)span_x);
        int32_t by = 56 + (int32_t)((frame_idx * 5) % (uint64_t)span_y);
        int32_t bar_w = (int32_t)((frame_idx * 16) % (uint64_t)w);

        uint32_t ar = (uint32_t)(60 + ((frame_idx * 7) & 0x7F));
        uint32_t ag = (uint32_t)(140 + ((frame_idx * 3) & 0x5F));
        uint32_t ab = (uint32_t)(240 - ((frame_idx * 5) & 0x7F));
        double rf = (double)ar / 255.0;
        double gf = (double)ag / 255.0;
        double bf = (double)ab / 255.0;
        double yf = 0.2126 * rf + 0.7152 * gf + 0.0722 * bf;
        double uf = -0.114572106 * rf - 0.385427894 * gf + 0.5 * bf + 0.5;
        double vf = 0.5 * rf - 0.454152908 * gf - 0.045847092 * bf + 0.5;
        if (yf < 0.0) yf = 0.0; else if (yf > 1.0) yf = 1.0;
        if (uf < 0.0) uf = 0.0; else if (uf > 1.0) uf = 1.0;
        if (vf < 0.0) vf = 0.0; else if (vf > 1.0) vf = 1.0;

        MetalOverlayParams p;
        memset(&p, 0, sizeof(p));
        p.width = (uint32_t)w;
        p.height = (uint32_t)h;
        p.box_x = (uint32_t)bx;
        p.box_y = (uint32_t)by;
        p.box_w = (uint32_t)box_w;
        p.box_h = (uint32_t)box_h;
        p.old_x = sl ? sl->old_x : 0;
        p.old_y = sl ? sl->old_y : 0;
        p.old_w = sl ? sl->old_w : 0;
        p.old_h = sl ? sl->old_h : 0;
        p.bar_w = (uint32_t)bar_w;
        p.old_bar_w = sl ? sl->old_bar_w : 0;
        p.box_r = ar;
        p.box_g = ag;
        p.box_b = ab;
        p.box_y_val = (uint32_t)(yf * 255.0 + 0.5);
        p.box_u_val = (uint32_t)(uf * 255.0 + 0.5);
        p.box_v_val = (uint32_t)(vf * 255.0 + 0.5);
        build_barcode_u32(frame_idx, wall_unix_us, &p.barcode_lo, &p.barcode_mid, &p.barcode_hi);

        id<MTLCommandBuffer> cbuf = [pool->queue commandBufferWithUnretainedReferences];
        if (fresh) {
            id<MTLBlitCommandEncoder> blt = [cbuf blitCommandEncoder];
            [blt copyFromTexture:pool->static0
                     sourceSlice:0
                     sourceLevel:0
                    sourceOrigin:MTLOriginMake(0, 0, 0)
                      sourceSize:MTLSizeMake((NSUInteger)w, (NSUInteger)h, 1)
                       toTexture:dst0
                destinationSlice:0
                destinationLevel:0
               destinationOrigin:MTLOriginMake(0, 0, 0)];
            if (is_biplanar) {
                NSUInteger uvW = (pool->fmt_mode == METAL_DEMO_FMT_420F) ? (NSUInteger)((w + 1) / 2) : (NSUInteger)w;
                NSUInteger uvH = (pool->fmt_mode == METAL_DEMO_FMT_420F) ? (NSUInteger)((h + 1) / 2) : (NSUInteger)h;
                [blt copyFromTexture:pool->static1
                         sourceSlice:0
                         sourceLevel:0
                        sourceOrigin:MTLOriginMake(0, 0, 0)
                          sourceSize:MTLSizeMake(uvW, uvH, 1)
                           toTexture:dst1
                    destinationSlice:0
                    destinationLevel:0
                   destinationOrigin:MTLOriginMake(0, 0, 0)];
            }
            [blt endEncoding];
        }

        id<MTLComputeCommandEncoder> ce = [cbuf computeCommandEncoder];
        [ce setTexture:pool->static0 atIndex:0];
        if (is_biplanar) {
            [ce setTexture:pool->static1 atIndex:1];
        }
        [ce setTexture:dst0 atIndex:2];
        if (is_biplanar) {
            [ce setTexture:dst1 atIndex:3];
        }
        [ce setBytes:&p length:sizeof(p) atIndex:0];

        if (!fresh && p.old_w > 0 && p.old_h > 0) {
            // Pad restore rect by 2px in 420f mode so 2x2 chroma blocks at edges restore cleanly.
            if (pool->fmt_mode == METAL_DEMO_FMT_420F) {
                uint32_t rx = p.old_x & ~1u;
                uint32_t ry = p.old_y & ~1u;
                uint32_t rw = ((p.old_x + p.old_w + 1u) & ~1u) - rx;
                uint32_t rh = ((p.old_y + p.old_h + 1u) & ~1u) - ry;
                p.old_x = rx;
                p.old_y = ry;
                p.old_w = rw;
                p.old_h = rh;
                [ce setBytes:&p length:sizeof(p) atIndex:0];
            }
            [ce setComputePipelineState:pool->pso_restore];
            [ce dispatchThreadgroups:MTLSizeMake((p.old_w + 15u) / 16u, (p.old_h + 15u) / 16u, 1)
               threadsPerThreadgroup:MTLSizeMake(16, 16, 1)];
        }

        [ce setComputePipelineState:pool->pso_box];
        [ce dispatchThreadgroups:MTLSizeMake((p.box_w + 15u) / 16u, (p.box_h + 15u) / 16u, 1)
           threadsPerThreadgroup:MTLSizeMake(16, 16, 1)];

        [ce setComputePipelineState:pool->pso_bar];
        uint32_t bar_span = (p.bar_w > p.old_bar_w) ? p.bar_w : p.old_bar_w;
        if (bar_span < 336u) bar_span = 336u;
        [ce dispatchThreadgroups:MTLSizeMake((bar_span + 15u) / 16u, (54u + 15u) / 16u, 1)
           threadsPerThreadgroup:MTLSizeMake(16, 16, 1)];
        [ce endEncoding];

        [cbuf commit];
        [cbuf waitUntilCompleted];

        if (sl != NULL) {
            sl->old_x = (uint32_t)bx;
            sl->old_y = (uint32_t)by;
            sl->old_w = (uint32_t)box_w;
            sl->old_h = (uint32_t)box_h;
            sl->old_bar_w = (uint32_t)bar_w;
        }
        if (transient_tex) {
            [dst0 release];
            [dst1 release];
        }

        if (out_gpu_us) {
            double gstart = cbuf.GPUStartTime;
            double gend = cbuf.GPUEndTime;
            *out_gpu_us = (gend > gstart) ? (uint32_t)((gend - gstart) * 1e6) : 0;
        }
        pthread_mutex_unlock(&pool->mu);
    }

    if (out_gen_us) {
        *out_gen_us = (uint32_t)((metal_now_ns() - t0_ns) / 1000ULL);
    }
    return (void *)pb;
}

// ============================================================================
// Zero-Copy Metal GPU Scaler & CSC (32BGRA / 444f / 420f -> 444f / 420f)
// ============================================================================

typedef struct MetalScalerSlot {
    IOSurfaceID sid;
    id<MTLTexture> tex0;
    id<MTLTexture> tex1;
} MetalScalerSlot;

#define METAL_SCALER_MAX_SLOTS 16

struct MetalScalerHandle {
    pthread_mutex_t mu;
    int32_t dst_w;
    int32_t dst_h;
    int32_t dst_fmt_mode;
    CVPixelBufferPoolRef pool;
    id<MTLCommandQueue> queue;
    id<MTLComputePipelineState> pso_bgra;
    id<MTLComputePipelineState> pso_bgra_csc;
    id<MTLComputePipelineState> pso_biplanar;
    MTLTextureDescriptor *dst_desc0;
    MTLTextureDescriptor *dst_desc1;
    MetalScalerSlot dst_slots[METAL_SCALER_MAX_SLOTS];
    int32_t dst_slot_count;
};

MetalScalerHandle *metal_scaler_create(int32_t dst_width, int32_t dst_height, int32_t dst_fmt_mode) {
    if (dst_width <= 0 || dst_height <= 0) return NULL;
    if (!metal_ensure_shared()) return NULL;

    @autoreleasepool {
        MetalScalerHandle *s = (MetalScalerHandle *)calloc(1, sizeof(MetalScalerHandle));
        if (!s) return NULL;
        pthread_mutex_init(&s->mu, NULL);
        s->dst_w = dst_width;
        s->dst_h = dst_height;
        s->dst_fmt_mode = (dst_fmt_mode == METAL_DEMO_FMT_420F) ? METAL_DEMO_FMT_420F : METAL_DEMO_FMT_444F;

        OSType cv_fmt = (s->dst_fmt_mode == METAL_DEMO_FMT_420F)
            ? kCVPixelFormatType_420YpCbCr8BiPlanarFullRange
            : kCVPixelFormatType_444YpCbCr8BiPlanarFullRange;
        s->pool = create_metal_iosurface_pool(dst_width, dst_height, cv_fmt);
        s->queue = [g_metal_dev newCommandQueue];
        s->pso_bgra = make_pso(s->dst_fmt_mode == METAL_DEMO_FMT_420F ? @"scale_bgra_to_420f" : @"scale_bgra_to_444f");
        if (s->dst_fmt_mode == METAL_DEMO_FMT_444F) {
            s->pso_bgra_csc = make_pso(@"csc_bgra_to_444f");
        }
        s->pso_biplanar = make_pso(s->dst_fmt_mode == METAL_DEMO_FMT_420F ? @"scale_biplanar_to_420f" : @"scale_biplanar_to_444f");

        NSUInteger uvW = (s->dst_fmt_mode == METAL_DEMO_FMT_420F) ? (NSUInteger)((dst_width + 1) / 2) : (NSUInteger)dst_width;
        NSUInteger uvH = (s->dst_fmt_mode == METAL_DEMO_FMT_420F) ? (NSUInteger)((dst_height + 1) / 2) : (NSUInteger)dst_height;

        s->dst_desc0 = [[MTLTextureDescriptor texture2DDescriptorWithPixelFormat:MTLPixelFormatR8Unorm
                                                                           width:(NSUInteger)dst_width
                                                                          height:(NSUInteger)dst_height
                                                                       mipmapped:NO] retain];
        s->dst_desc0.usage = MTLTextureUsageShaderWrite;

        s->dst_desc1 = [[MTLTextureDescriptor texture2DDescriptorWithPixelFormat:MTLPixelFormatRG8Unorm
                                                                           width:uvW
                                                                          height:uvH
                                                                       mipmapped:NO] retain];
        s->dst_desc1.usage = MTLTextureUsageShaderWrite;

        if (!s->pool || !s->queue || !s->pso_bgra || !s->pso_biplanar) {
            metal_scaler_destroy(s);
            return NULL;
        }
        return s;
    }
}

void metal_scaler_destroy(MetalScalerHandle *scaler) {
    if (!scaler) return;
    @autoreleasepool {
        pthread_mutex_lock(&scaler->mu);
        for (int32_t i = 0; i < scaler->dst_slot_count; i++) {
            [scaler->dst_slots[i].tex0 release];
            [scaler->dst_slots[i].tex1 release];
        }
        scaler->dst_slot_count = 0;
        if (scaler->pool) {
            CVPixelBufferPoolRelease(scaler->pool);
            scaler->pool = NULL;
        }
        [scaler->dst_desc0 release];
        [scaler->dst_desc1 release];
        [scaler->pso_bgra release];
        [scaler->pso_bgra_csc release];
        [scaler->pso_biplanar release];
        [scaler->queue release];
        pthread_mutex_unlock(&scaler->mu);
        pthread_mutex_destroy(&scaler->mu);
        free(scaler);
    }
}

void *metal_scaler_convert(
    MetalScalerHandle *scaler,
    void *src_cv_pixel_buffer,
    uint32_t *out_us
) {
    if (!scaler || !scaler->pool || !src_cv_pixel_buffer) return NULL;
    uint64_t t0_ns = metal_now_ns();
    CVPixelBufferRef srcPB = (CVPixelBufferRef)src_cv_pixel_buffer;
    IOSurfaceRef srcSurf = CVPixelBufferGetIOSurface(srcPB);
    if (!srcSurf) return NULL;

    @autoreleasepool {
        pthread_mutex_lock(&scaler->mu);
        CVPixelBufferRef dstPB = NULL;
        if (CVPixelBufferPoolCreatePixelBuffer(kCFAllocatorDefault, scaler->pool, &dstPB) != kCVReturnSuccess || dstPB == NULL) {
            pthread_mutex_unlock(&scaler->mu);
            return NULL;
        }
        IOSurfaceRef dstSurf = CVPixelBufferGetIOSurface(dstPB);
        if (!dstSurf) {
            CVPixelBufferRelease(dstPB);
            pthread_mutex_unlock(&scaler->mu);
            return NULL;
        }

        IOSurfaceID dstSid = IOSurfaceGetID(dstSurf);
        id<MTLTexture> dstY = nil;
        id<MTLTexture> dstUV = nil;
        int transient_dst = 0;
        if (dstSid != 0) {
            for (int32_t i = 0; i < scaler->dst_slot_count; i++) {
                if (scaler->dst_slots[i].sid == dstSid) {
                    dstY = scaler->dst_slots[i].tex0;
                    dstUV = scaler->dst_slots[i].tex1;
                    break;
                }
            }
        }
        if (!dstY || !dstUV) {
            dstY = [g_metal_dev newTextureWithDescriptor:scaler->dst_desc0 iosurface:dstSurf plane:0];
            dstUV = [g_metal_dev newTextureWithDescriptor:scaler->dst_desc1 iosurface:dstSurf plane:1];
            attach_rec709(dstPB);
            if (dstSid != 0 && scaler->dst_slot_count < METAL_SCALER_MAX_SLOTS && dstY != nil && dstUV != nil) {
                MetalScalerSlot *sl = &scaler->dst_slots[scaler->dst_slot_count++];
                sl->sid = dstSid;
                sl->tex0 = dstY;
                sl->tex1 = dstUV;
            } else {
                transient_dst = 1;
            }
        }

        OSType srcFmt = CVPixelBufferGetPixelFormatType(srcPB);
        size_t planes = CVPixelBufferGetPlaneCount(srcPB);
        size_t srcW = CVPixelBufferGetWidth(srcPB);
        size_t srcH = CVPixelBufferGetHeight(srcPB);
        id<MTLTexture> src0 = nil;
        id<MTLTexture> src1 = nil;

        if (planes >= 2) {
            MTLTextureDescriptor *sd0 = [MTLTextureDescriptor texture2DDescriptorWithPixelFormat:MTLPixelFormatR8Unorm
                                                                                           width:CVPixelBufferGetWidthOfPlane(srcPB, 0)
                                                                                          height:CVPixelBufferGetHeightOfPlane(srcPB, 0)
                                                                                       mipmapped:NO];
            sd0.usage = MTLTextureUsageShaderRead;
            MTLTextureDescriptor *sd1 = [MTLTextureDescriptor texture2DDescriptorWithPixelFormat:MTLPixelFormatRG8Unorm
                                                                                           width:CVPixelBufferGetWidthOfPlane(srcPB, 1)
                                                                                          height:CVPixelBufferGetHeightOfPlane(srcPB, 1)
                                                                                       mipmapped:NO];
            sd1.usage = MTLTextureUsageShaderRead;
            src0 = [g_metal_dev newTextureWithDescriptor:sd0 iosurface:srcSurf plane:0];
            src1 = [g_metal_dev newTextureWithDescriptor:sd1 iosurface:srcSurf plane:1];
        } else if (srcFmt == kCVPixelFormatType_32BGRA) {
            MTLTextureDescriptor *sd0 = [MTLTextureDescriptor texture2DDescriptorWithPixelFormat:MTLPixelFormatBGRA8Unorm
                                                                                           width:srcW
                                                                                          height:srcH
                                                                                       mipmapped:NO];
            sd0.usage = MTLTextureUsageShaderRead;
            src0 = [g_metal_dev newTextureWithDescriptor:sd0 iosurface:srcSurf plane:0];
        }

        if (!dstY || !dstUV || !src0 || (planes >= 2 && !src1)) {
            [src0 release];
            [src1 release];
            if (transient_dst) {
                [dstY release];
                [dstUV release];
            }
            CVPixelBufferRelease(dstPB);
            pthread_mutex_unlock(&scaler->mu);
            return NULL;
        }

        MetalScaleParams sp = { (uint32_t)scaler->dst_w, (uint32_t)scaler->dst_h };
        id<MTLCommandBuffer> cbuf = [scaler->queue commandBufferWithUnretainedReferences];
        id<MTLComputeCommandEncoder> ce = [cbuf computeCommandEncoder];
        if (planes >= 2) {
            [ce setComputePipelineState:scaler->pso_biplanar];
            [ce setTexture:src0 atIndex:0];
            [ce setTexture:src1 atIndex:1];
            [ce setTexture:dstY atIndex:2];
            [ce setTexture:dstUV atIndex:3];
            [ce setBytes:&sp length:sizeof(sp) atIndex:0];
            [ce dispatchThreadgroups:MTLSizeMake((NSUInteger)((scaler->dst_w + 15) / 16), (NSUInteger)((scaler->dst_h + 15) / 16), 1)
               threadsPerThreadgroup:MTLSizeMake(16, 16, 1)];
        } else if (scaler->pso_bgra_csc != nil && srcW == (size_t)scaler->dst_w && srcH == (size_t)scaler->dst_h) {
            NSUInteger xThreads = (NSUInteger)((scaler->dst_w + 3) / 4);
            [ce setComputePipelineState:scaler->pso_bgra_csc];
            [ce setTexture:src0 atIndex:0];
            [ce setTexture:dstY atIndex:1];
            [ce setTexture:dstUV atIndex:2];
            [ce setBytes:&sp length:sizeof(sp) atIndex:0];
            [ce dispatchThreadgroups:MTLSizeMake((xThreads + 15) / 16, (NSUInteger)((scaler->dst_h + 15) / 16), 1)
               threadsPerThreadgroup:MTLSizeMake(16, 16, 1)];
        } else {
            [ce setComputePipelineState:scaler->pso_bgra];
            [ce setTexture:src0 atIndex:0];
            [ce setTexture:dstY atIndex:1];
            [ce setTexture:dstUV atIndex:2];
            [ce setBytes:&sp length:sizeof(sp) atIndex:0];
            [ce dispatchThreadgroups:MTLSizeMake((NSUInteger)((scaler->dst_w + 15) / 16), (NSUInteger)((scaler->dst_h + 15) / 16), 1)
               threadsPerThreadgroup:MTLSizeMake(16, 16, 1)];
        }
        [ce endEncoding];
        [cbuf commit];
        [cbuf waitUntilCompleted];

        [src0 release];
        [src1 release];
        if (transient_dst) {
            [dstY release];
            [dstUV release];
        }
        pthread_mutex_unlock(&scaler->mu);

        if (out_us) {
            *out_us = (uint32_t)((metal_now_ns() - t0_ns) / 1000ULL);
        }
        return (void *)dstPB;
    }
}

int32_t metal_inspect_demo_frame(
    void *cv_pixel_buffer,
    uint8_t out_barcode[10],
    int32_t *out_chroma_delta
) {
    if (!cv_pixel_buffer || !out_barcode) return -1;
    CVPixelBufferRef pb = (CVPixelBufferRef)cv_pixel_buffer;
    memset(out_barcode, 0, 10);
    if (out_chroma_delta) *out_chroma_delta = 0;

    int32_t w = (int32_t)CVPixelBufferGetWidth(pb);
    int32_t h = (int32_t)CVPixelBufferGetHeight(pb);
    if (w < 424 || h < 40) return -1;

    CVPixelBufferLockBaseAddress(pb, kCVPixelBufferLock_ReadOnly);
    size_t planes = CVPixelBufferGetPlaneCount(pb);
    if (planes >= 2) {
        const uint8_t *y_base = (const uint8_t *)CVPixelBufferGetBaseAddressOfPlane(pb, 0);
        size_t y_stride = CVPixelBufferGetBytesPerRowOfPlane(pb, 0);
        for (int bit = 0; bit < 80; bit++) {
            int row = bit / 40;
            int col = bit % 40;
            int sx = 8 + col * 8 + 4;
            int sy = 8 + row * 12 + 6;
            uint8_t luma = y_base[(size_t)sy * y_stride + (size_t)sx];
            if (luma >= 128) {
                out_barcode[bit >> 3] |= (uint8_t)(1u << (7 - (bit & 7)));
            }
        }
        if (out_chroma_delta && CVPixelBufferGetWidthOfPlane(pb, 1) == (size_t)w) {
            const uint8_t *uv_base = (const uint8_t *)CVPixelBufferGetBaseAddressOfPlane(pb, 1);
            size_t uv_stride = CVPixelBufferGetBytesPerRowOfPlane(pb, 1);
            const uint8_t *row_uv = uv_base + (size_t)16 * uv_stride;
            int32_t cb_even = row_uv[352 * 2];
            int32_t cr_even = row_uv[352 * 2 + 1];
            int32_t cb_odd = row_uv[353 * 2];
            int32_t cr_odd = row_uv[353 * 2 + 1];
            int32_t dcb = cb_odd - cb_even; if (dcb < 0) dcb = -dcb;
            int32_t dcr = cr_odd - cr_even; if (dcr < 0) dcr = -dcr;
            *out_chroma_delta = dcb + dcr;
        }
    } else {
        const uint8_t *base = (const uint8_t *)CVPixelBufferGetBaseAddress(pb);
        size_t stride = CVPixelBufferGetBytesPerRow(pb);
        for (int bit = 0; bit < 80; bit++) {
            int row = bit / 40;
            int col = bit % 40;
            int sx = 8 + col * 8 + 4;
            int sy = 8 + row * 12 + 6;
            const uint8_t *px = base + (size_t)sy * stride + (size_t)sx * 4;
            if (px[1] >= 128) {
                out_barcode[bit >> 3] |= (uint8_t)(1u << (7 - (bit & 7)));
            }
        }
        if (out_chroma_delta) {
            const uint8_t *row_px = base + (size_t)16 * stride;
            int32_t dr = (int32_t)row_px[353 * 4 + 2] - (int32_t)row_px[352 * 4 + 2];
            if (dr < 0) dr = -dr;
            *out_chroma_delta = dr;
        }
    }
    CVPixelBufferUnlockBaseAddress(pb, kCVPixelBufferLock_ReadOnly);
    return 0;
}

uint32_t metal_pixel_buffer_format(void *cv_pixel_buffer) {
    if (!cv_pixel_buffer) return 0;
    return (uint32_t)CVPixelBufferGetPixelFormatType((CVPixelBufferRef)cv_pixel_buffer);
}
