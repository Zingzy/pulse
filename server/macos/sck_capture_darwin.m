#import <Foundation/Foundation.h>
#import <ScreenCaptureKit/ScreenCaptureKit.h>
#import <CoreAudio/CoreAudioTypes.h>
#import <CoreGraphics/CoreGraphics.h>
#import <CoreMedia/CoreMedia.h>
#import <CoreVideo/CoreVideo.h>
#import <ApplicationServices/ApplicationServices.h>

#include <errno.h>
#include <math.h>
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/time.h>
#include <time.h>

#include "sck_capture_darwin.h"

static inline uint64_t sck_monotonic_now_ns(void) {
    return clock_gettime_nsec_np(CLOCK_UPTIME_RAW);
}

static void write_err(char *buf, size_t len, const char *msg) {
    if (!buf || len == 0) return;
    if (!msg) {
        buf[0] = '\0';
        return;
    }
    snprintf(buf, len, "%s", msg);
}

int32_t sck_preflight_screen_capture(void) {
    return CGPreflightScreenCaptureAccess() ? 1 : 0;
}

int32_t cg_preflight_accessibility(void) {
    return AXIsProcessTrusted() ? 1 : 0;
}

void sck_main_display_pixel_size(int32_t *out_w, int32_t *out_h) {
    CGDirectDisplayID mainID = CGMainDisplayID();
    int32_t w = (int32_t)CGDisplayPixelsWide(mainID);
    int32_t h = (int32_t)CGDisplayPixelsHigh(mainID);
    CGDisplayModeRef mode = CGDisplayCopyDisplayMode(mainID);
    if (mode != NULL) {
        size_t pw = CGDisplayModeGetPixelWidth(mode);
        size_t ph = CGDisplayModeGetPixelHeight(mode);
        if (pw > 0 && ph > 0) {
            w = (int32_t)pw;
            h = (int32_t)ph;
        }
        CGDisplayModeRelease(mode);
    }
    if (out_w) *out_w = w;
    if (out_h) *out_h = h;
}

// ============================================================================
// ScreenCaptureKit Zero-Copy Capture (SCStream -> Retained CVPixelBufferRef)
// ============================================================================

@class PulseSCKDelegate;

#define SCK_AUDIO_FRAME_SAMPLES 960
#define SCK_AUDIO_FRAME_BYTES   (SCK_AUDIO_FRAME_SAMPLES * 2 * 2)
#define SCK_AUDIO_RING_SLOTS    32

typedef struct SCKAudioSlot {
    uint8_t pcm[SCK_AUDIO_FRAME_BYTES];
    uint64_t ts_us;
} SCKAudioSlot;

struct SCKCaptureHandle {
    pthread_mutex_t mu;
    pthread_cond_t cond;

    int32_t req_width;
    int32_t req_height;
    int32_t actual_width;
    int32_t actual_height;
    int32_t fps;
    int32_t chroma_mode;
    int32_t capture_audio;
    int32_t hide_remote_cursor;

    SCStream *stream;
    PulseSCKDelegate *delegate;
    dispatch_queue_t queue;
    dispatch_queue_t audio_queue;

    CVPixelBufferRef pending_pb;
    uint64_t pending_ts_ns;
    float pending_dirty_pct;
    int32_t pending_dirty_rects;
    int32_t pending_has_dirty;

    int32_t started;
    int32_t stopped;

    // Independent mutex/condvar + 20ms PCM16 accumulator ring for SCStreamOutputTypeAudio.
    pthread_mutex_t audio_mu;
    pthread_cond_t audio_cond;
    int32_t audio_stopped;
    uint64_t audio_start_ns;
    int16_t audio_accum[SCK_AUDIO_FRAME_SAMPLES * 2];
    int32_t audio_accum_frames;
    SCKAudioSlot audio_ring[SCK_AUDIO_RING_SLOTS];
    int32_t audio_head;
    int32_t audio_tail;
    int32_t audio_count;
};

static inline int16_t sck_float_to_s16(float v) {
    if (isnan(v)) return 0;
    if (v >= 1.0f) return 32767;
    if (v <= -1.0f) return -32768;
    long s = lroundf(v * 32767.0f);
    if (s > 32767) return 32767;
    if (s < -32768) return -32768;
    return (int16_t)s;
}

int32_t sck_convert_float32_to_pcm16_interleaved(
    const float *left_or_interleaved,
    const float *right_planar,
    int32_t num_frames,
    int32_t src_channels,
    int32_t non_interleaved,
    int16_t *out_stereo_pcm16
) {
    if (!left_or_interleaved || !out_stereo_pcm16 || num_frames <= 0 || src_channels <= 0) {
        return 0;
    }
    if (src_channels == 1) {
        for (int32_t i = 0; i < num_frames; i++) {
            int16_t s = sck_float_to_s16(left_or_interleaved[i]);
            out_stereo_pcm16[i * 2] = s;
            out_stereo_pcm16[i * 2 + 1] = s;
        }
        return num_frames;
    }
    if (non_interleaved) {
        const float *rptr = right_planar ? right_planar : left_or_interleaved;
        for (int32_t i = 0; i < num_frames; i++) {
            out_stereo_pcm16[i * 2] = sck_float_to_s16(left_or_interleaved[i]);
            out_stereo_pcm16[i * 2 + 1] = sck_float_to_s16(rptr[i]);
        }
        return num_frames;
    }
    for (int32_t i = 0; i < num_frames; i++) {
        out_stereo_pcm16[i * 2] = sck_float_to_s16(left_or_interleaved[i * src_channels]);
        out_stereo_pcm16[i * 2 + 1] = sck_float_to_s16(left_or_interleaved[i * src_channels + 1]);
    }
    return num_frames;
}

static void sck_push_audio_pcm16(SCKCaptureHandle *cap, const int16_t *stereo_samples, int32_t num_frames) {
    if (!cap || !stereo_samples || num_frames <= 0) return;

    pthread_mutex_lock(&cap->audio_mu);
    if (cap->audio_stopped) {
        pthread_mutex_unlock(&cap->audio_mu);
        return;
    }
    uint64_t now_ns = sck_monotonic_now_ns();
    if (cap->audio_start_ns == 0) {
        cap->audio_start_ns = now_ns;
    }
    uint64_t ts_us = (now_ns > cap->audio_start_ns) ? ((now_ns - cap->audio_start_ns) / 1000ULL) : 0;

    int32_t off = 0;
    while (off < num_frames) {
        int32_t need = SCK_AUDIO_FRAME_SAMPLES - cap->audio_accum_frames;
        int32_t take = num_frames - off;
        if (take > need) take = need;

        memcpy(
            cap->audio_accum + cap->audio_accum_frames * 2,
            stereo_samples + off * 2,
            (size_t)take * 2 * sizeof(int16_t)
        );
        cap->audio_accum_frames += take;
        off += take;

        if (cap->audio_accum_frames == SCK_AUDIO_FRAME_SAMPLES) {
            if (cap->audio_count == SCK_AUDIO_RING_SLOTS) {
                cap->audio_head = (cap->audio_head + 1) % SCK_AUDIO_RING_SLOTS;
                cap->audio_count--;
            }
            SCKAudioSlot *slot = &cap->audio_ring[cap->audio_tail];
            memcpy(slot->pcm, cap->audio_accum, SCK_AUDIO_FRAME_BYTES);
            slot->ts_us = ts_us;
            cap->audio_tail = (cap->audio_tail + 1) % SCK_AUDIO_RING_SLOTS;
            cap->audio_count++;
            cap->audio_accum_frames = 0;
            pthread_cond_signal(&cap->audio_cond);
        }
    }
    pthread_mutex_unlock(&cap->audio_mu);
}

static void sck_handle_audio_sample_buffer(SCKCaptureHandle *cap, CMSampleBufferRef sampleBuffer) {
    if (!cap || !cap->capture_audio || !sampleBuffer || !CMSampleBufferDataIsReady(sampleBuffer)) {
        return;
    }
    CMFormatDescriptionRef fmt = CMSampleBufferGetFormatDescription(sampleBuffer);
    const AudioStreamBasicDescription *asbd = fmt ? CMAudioFormatDescriptionGetStreamBasicDescription(fmt) : NULL;
    if (!asbd || asbd->mFormatID != kAudioFormatLinearPCM || asbd->mChannelsPerFrame == 0) {
        return;
    }

    uint8_t abl_storage[sizeof(AudioBufferList) + sizeof(AudioBuffer) * 4];
    AudioBufferList *abl = (AudioBufferList *)abl_storage;
    CMBlockBufferRef blockBuf = NULL;
    OSStatus st = CMSampleBufferGetAudioBufferListWithRetainedBlockBuffer(
        sampleBuffer,
        NULL,
        abl,
        sizeof(abl_storage),
        kCFAllocatorDefault,
        kCFAllocatorDefault,
        kCMSampleBufferFlag_AudioBufferList_Assure16ByteAlignment,
        &blockBuf
    );
    if (st != noErr || blockBuf == NULL || abl->mNumberBuffers == 0) {
        if (blockBuf) CFRelease(blockBuf);
        return;
    }

    int32_t num_frames = (int32_t)CMSampleBufferGetNumSamples(sampleBuffer);
    if (num_frames <= 0) {
        CFRelease(blockBuf);
        return;
    }

    int32_t is_float = (asbd->mFormatFlags & kAudioFormatFlagIsFloat) != 0;
    int32_t non_interleaved = (asbd->mFormatFlags & kAudioFormatFlagIsNonInterleaved) != 0;
    int32_t channels = (int32_t)asbd->mChannelsPerFrame;

    if (is_float && asbd->mBitsPerChannel == 32) {
        int16_t stack_buf[2048 * 2];
        int16_t *dst = (num_frames <= 2048) ? stack_buf : (int16_t *)malloc((size_t)num_frames * 2 * sizeof(int16_t));
        if (dst) {
            const float *p0 = (const float *)abl->mBuffers[0].mData;
            const float *p1 = (non_interleaved && abl->mNumberBuffers >= 2)
                ? (const float *)abl->mBuffers[1].mData
                : NULL;
            int32_t written = sck_convert_float32_to_pcm16_interleaved(p0, p1, num_frames, channels, non_interleaved, dst);
            if (written > 0) {
                sck_push_audio_pcm16(cap, dst, written);
            }
            if (dst != stack_buf) {
                free(dst);
            }
        }
    } else if (!is_float && asbd->mBitsPerChannel == 16 && !non_interleaved && channels == 2 && abl->mBuffers[0].mData) {
        sck_push_audio_pcm16(cap, (const int16_t *)abl->mBuffers[0].mData, num_frames);
    }

    CFRelease(blockBuf);
}

@interface PulseSCKDelegate : NSObject <SCStreamOutput, SCStreamDelegate> {
@public
    SCKCaptureHandle *owner;
}
@end

@implementation PulseSCKDelegate

- (void)stream:(SCStream *)stream
didOutputSampleBuffer:(CMSampleBufferRef)sampleBuffer
        ofType:(SCStreamOutputType)type {
    (void)stream;
    if (!sampleBuffer || !CMSampleBufferIsValid(sampleBuffer)) {
        return;
    }
    SCKCaptureHandle *cap = self->owner;
    if (!cap) return;

    if (@available(macOS 13.0, *)) {
        if (type == SCStreamOutputTypeAudio) {
            sck_handle_audio_sample_buffer(cap, sampleBuffer);
            return;
        }
    }
    if (type != SCStreamOutputTypeScreen) {
        return;
    }

    // Inspect ScreenCaptureKit frame status and dirty rects metadata.
    float dirty_pct = 100.0f;
    int32_t dirty_rects = 0;
    int32_t has_dirty = 0;

    CFArrayRef attachments = CMSampleBufferGetSampleAttachmentsArray(sampleBuffer, false);
    if (attachments != NULL && CFArrayGetCount(attachments) > 0) {
        CFDictionaryRef dict = (CFDictionaryRef)CFArrayGetValueAtIndex(attachments, 0);
        if (dict != NULL) {
            NSNumber *statusNum = (NSNumber *)CFDictionaryGetValue(dict, (const void *)SCStreamFrameInfoStatus);
            if (statusNum != nil) {
                SCFrameStatus st = (SCFrameStatus)[statusNum integerValue];
                if (st != SCFrameStatusComplete) {
                    // Screen is idle/blank/suspended: skip encode completely.
                    return;
                }
            }
            NSArray *rects = (NSArray *)CFDictionaryGetValue(dict, (const void *)SCStreamFrameInfoDirtyRects);
            if (rects != nil && [rects count] > 0) {
                double area = 0.0;
                for (id item in rects) {
                    CGRect r = CGRectZero;
                    if ([item isKindOfClass:[NSValue class]]) {
                        r = [(NSValue *)item rectValue];
                    } else if (CFGetTypeID((__bridge CFTypeRef)item) == CFDictionaryGetTypeID()) {
                        CGRectMakeWithDictionaryRepresentation((CFDictionaryRef)item, &r);
                    }
                    if (r.size.width > 0 && r.size.height > 0) {
                        area += (double)r.size.width * (double)r.size.height;
                        dirty_rects++;
                    }
                }
                if (dirty_rects > 0) {
                    has_dirty = 1;
                    double total_area = (double)cap->actual_width * (double)cap->actual_height;
                    if (total_area > 0) {
                        double pct = (area / total_area) * 100.0;
                        if (pct > 100.0) pct = 100.0;
                        dirty_pct = (float)pct;
                    }
                }
            }
        }
    }

    CVImageBufferRef img = CMSampleBufferGetImageBuffer(sampleBuffer);
    if (!img) {
        return;
    }

    CVPixelBufferRetain(img);
    uint64_t now_ns = sck_monotonic_now_ns();

    pthread_mutex_lock(&cap->mu);
    if (cap->stopped) {
        pthread_mutex_unlock(&cap->mu);
        CVPixelBufferRelease(img);
        return;
    }
    if (cap->pending_pb != NULL) {
        CVPixelBufferRelease(cap->pending_pb);
    }
    cap->pending_pb = img;
    cap->pending_ts_ns = now_ns;
    cap->pending_dirty_pct = dirty_pct;
    cap->pending_dirty_rects = dirty_rects;
    cap->pending_has_dirty = has_dirty;
    cap->actual_width = (int32_t)CVPixelBufferGetWidth(img);
    cap->actual_height = (int32_t)CVPixelBufferGetHeight(img);
    pthread_cond_signal(&cap->cond);
    pthread_mutex_unlock(&cap->mu);
}

- (void)stream:(SCStream *)stream didStopWithError:(NSError *)error {
    (void)stream;
    (void)error;
    SCKCaptureHandle *cap = self->owner;
    if (!cap) return;
    pthread_mutex_lock(&cap->mu);
    cap->stopped = 1;
    pthread_cond_broadcast(&cap->cond);
    pthread_mutex_unlock(&cap->mu);
    pthread_mutex_lock(&cap->audio_mu);
    cap->audio_stopped = 1;
    pthread_cond_broadcast(&cap->audio_cond);
    pthread_mutex_unlock(&cap->audio_mu);
}

@end

SCKCaptureHandle *sck_capture_create(
    int32_t width,
    int32_t height,
    int32_t fps,
    int32_t chroma_mode,
    char *err_buf,
    size_t err_buf_len
) {
    return sck_capture_create_ex(width, height, fps, chroma_mode, 0, err_buf, err_buf_len);
}

SCKCaptureHandle *sck_capture_create_ex(
    int32_t width,
    int32_t height,
    int32_t fps,
    int32_t chroma_mode,
    int32_t capture_audio,
    char *err_buf,
    size_t err_buf_len
) {
    return sck_capture_create_with_options(width, height, fps, chroma_mode, capture_audio, 0, err_buf, err_buf_len);
}

SCKCaptureHandle *sck_capture_create_with_options(
    int32_t width,
    int32_t height,
    int32_t fps,
    int32_t chroma_mode,
    int32_t capture_audio,
    int32_t hide_remote_cursor,
    char *err_buf,
    size_t err_buf_len
) {
    if (!CGPreflightScreenCaptureAccess()) {
        write_err(
            err_buf,
            err_buf_len,
            "macOS Screen Recording permission is not granted. Enable it in System Settings -> Privacy & Security -> Screen & System Audio Recording, or run with -demo to benchmark real VideoToolbox without Screen Recording permission."
        );
        return NULL;
    }
    if (width <= 0) width = 1920;
    if (height <= 0) height = 1080;
    if (fps <= 0) fps = 60;

    SCKCaptureHandle *cap = (SCKCaptureHandle *)calloc(1, sizeof(SCKCaptureHandle));
    if (!cap) {
        write_err(err_buf, err_buf_len, "out of memory allocating SCKCaptureHandle");
        return NULL;
    }
    pthread_mutex_init(&cap->mu, NULL);
    pthread_cond_init(&cap->cond, NULL);
    pthread_mutex_init(&cap->audio_mu, NULL);
    pthread_cond_init(&cap->audio_cond, NULL);
    cap->req_width = width;
    cap->req_height = height;
    cap->actual_width = width;
    cap->actual_height = height;
    cap->fps = fps;
    cap->chroma_mode = (chroma_mode == 1) ? 1 : 0;
    cap->capture_audio = capture_audio ? 1 : 0;
    cap->hide_remote_cursor = hide_remote_cursor ? 1 : 0;
    return cap;
}

int32_t sck_capture_start(SCKCaptureHandle *cap, char *err_buf, size_t err_buf_len) {
    if (!cap) {
        write_err(err_buf, err_buf_len, "nil capture handle");
        return -1;
    }
    if (!CGPreflightScreenCaptureAccess()) {
        write_err(
            err_buf,
            err_buf_len,
            "macOS Screen Recording permission is not granted. Enable it in System Settings -> Privacy & Security -> Screen & System Audio Recording, or run with -demo."
        );
        return -1;
    }

    @autoreleasepool {
        if (@available(macOS 12.3, *)) {
            __block SCShareableContent *content = nil;
            __block NSError *contentErr = nil;
            dispatch_semaphore_t sem = dispatch_semaphore_create(0);

            [SCShareableContent getShareableContentExcludingDesktopWindows:NO
                                                       onScreenWindowsOnly:YES
                                                         completionHandler:^(SCShareableContent *sc, NSError *err) {
                content = [sc retain];
                contentErr = [err retain];
                dispatch_semaphore_signal(sem);
            }];

            dispatch_time_t waitTime = dispatch_time(DISPATCH_TIME_NOW, (int64_t)(5 * NSEC_PER_SEC));
            if (dispatch_semaphore_wait(sem, waitTime) != 0) {
                dispatch_release(sem);
                write_err(err_buf, err_buf_len, "ScreenCaptureKit timed out enumerating displays");
                return -1;
            }
            dispatch_release(sem);

            if (contentErr != nil || content == nil) {
                const char *desc = contentErr ? [[contentErr localizedDescription] UTF8String] : "unknown error";
                write_err(err_buf, err_buf_len, desc);
                [contentErr release];
                [content release];
                return -1;
            }

            CGDirectDisplayID mainID = CGMainDisplayID();
            SCDisplay *targetDisplay = nil;
            for (SCDisplay *d in content.displays) {
                if (d.displayID == mainID) {
                    targetDisplay = d;
                    break;
                }
            }
            if (targetDisplay == nil && [content.displays count] > 0) {
                targetDisplay = [content.displays objectAtIndex:0];
            }
            if (targetDisplay == nil) {
                [content release];
                write_err(err_buf, err_buf_len, "ScreenCaptureKit found no active displays");
                return -1;
            }

            SCContentFilter *filter = [[SCContentFilter alloc] initWithDisplay:targetDisplay excludingWindows:@[]];
            SCStreamConfiguration *cfg = [[SCStreamConfiguration alloc] init];
            cfg.width = (size_t)cap->req_width;
            cfg.height = (size_t)cap->req_height;
            cfg.minimumFrameInterval = CMTimeMake(1, cap->fps);
            if (@available(macOS 14.0, *)) {
                cfg.captureResolution = SCCaptureResolutionBest;
            }
            // Full-range NV12 directly from macOS WindowServer GPU compositor avoids BGRA->YUV CSC pass
            // in 4:2:0 mode; 4:4:4 mode uses 32BGRA so AVE preserves full-resolution chroma.
            cfg.pixelFormat = (cap->chroma_mode == 1)
                ? kCVPixelFormatType_32BGRA
                : kCVPixelFormatType_420YpCbCr8BiPlanarFullRange;
            cfg.showsCursor = cap->hide_remote_cursor ? NO : YES;
            cfg.scalesToFit = YES;
            cfg.queueDepth = 3;
            if (@available(macOS 13.0, *)) {
                if (cap->capture_audio) {
                    cfg.capturesAudio = YES;
                    cfg.sampleRate = 48000;
                    cfg.channelCount = 2;
                    cfg.excludesCurrentProcessAudio = YES;
                }
            }

            PulseSCKDelegate *delegate = [[PulseSCKDelegate alloc] init];
            delegate->owner = cap;

            SCStream *stream = [[SCStream alloc] initWithFilter:filter configuration:cfg delegate:delegate];
            dispatch_queue_t q = dispatch_queue_create("ai.pulse.v8.sck.capture", DISPATCH_QUEUE_SERIAL);
            dispatch_queue_t aq = NULL;

            NSError *addErr = nil;
            BOOL added = [stream addStreamOutput:delegate
                                            type:SCStreamOutputTypeScreen
                              sampleHandlerQueue:q
                                           error:&addErr];
            if (!added) {
                const char *desc = addErr ? [[addErr localizedDescription] UTF8String] : "addStreamOutput failed";
                write_err(err_buf, err_buf_len, desc);
                [stream release];
                [delegate release];
                dispatch_release(q);
                [cfg release];
                [filter release];
                [content release];
                return -1;
            }

            if (@available(macOS 13.0, *)) {
                if (cap->capture_audio) {
                    aq = dispatch_queue_create("ai.pulse.v8.sck.audio", DISPATCH_QUEUE_SERIAL);
                    NSError *audioAddErr = nil;
                    BOOL audioAdded = [stream addStreamOutput:delegate
                                                         type:SCStreamOutputTypeAudio
                                           sampleHandlerQueue:aq
                                                        error:&audioAddErr];
                    if (!audioAdded) {
                        const char *desc = audioAddErr ? [[audioAddErr localizedDescription] UTF8String] : "addStreamOutput(audio) failed";
                        write_err(err_buf, err_buf_len, desc);
                        [stream release];
                        [delegate release];
                        dispatch_release(q);
                        dispatch_release(aq);
                        [cfg release];
                        [filter release];
                        [content release];
                        return -1;
                    }
                }
            }

            __block NSError *startErr = nil;
            dispatch_semaphore_t startSem = dispatch_semaphore_create(0);
            [stream startCaptureWithCompletionHandler:^(NSError *err) {
                startErr = [err retain];
                dispatch_semaphore_signal(startSem);
            }];
            dispatch_time_t startWait = dispatch_time(DISPATCH_TIME_NOW, (int64_t)(5 * NSEC_PER_SEC));
            if (dispatch_semaphore_wait(startSem, startWait) != 0) {
                dispatch_release(startSem);
                write_err(err_buf, err_buf_len, "ScreenCaptureKit startCapture timed out");
                [stream release];
                [delegate release];
                dispatch_release(q);
                if (aq) dispatch_release(aq);
                [cfg release];
                [filter release];
                [content release];
                return -1;
            }
            dispatch_release(startSem);

            if (startErr != nil) {
                const char *desc = [[startErr localizedDescription] UTF8String];
                write_err(err_buf, err_buf_len, desc);
                [startErr release];
                [stream release];
                [delegate release];
                dispatch_release(q);
                if (aq) dispatch_release(aq);
                [cfg release];
                [filter release];
                [content release];
                return -1;
            }

            pthread_mutex_lock(&cap->mu);
            cap->stream = stream;
            cap->delegate = delegate;
            cap->queue = q;
            cap->audio_queue = aq;
            cap->started = 1;
            cap->stopped = 0;
            pthread_mutex_unlock(&cap->mu);

            pthread_mutex_lock(&cap->audio_mu);
            cap->audio_stopped = 0;
            cap->audio_start_ns = sck_monotonic_now_ns();
            cap->audio_accum_frames = 0;
            cap->audio_head = 0;
            cap->audio_tail = 0;
            cap->audio_count = 0;
            pthread_mutex_unlock(&cap->audio_mu);

            [cfg release];
            [filter release];
            [content release];
            return 0;
        } else {
            write_err(err_buf, err_buf_len, "ScreenCaptureKit requires macOS 12.3 or newer");
            return -1;
        }
    }
}

void sck_capture_stop(SCKCaptureHandle *cap) {
    if (!cap) return;

    pthread_mutex_lock(&cap->mu);
    cap->stopped = 1;
    SCStream *stream = cap->stream;
    PulseSCKDelegate *delegate = cap->delegate;
    dispatch_queue_t q = cap->queue;
    dispatch_queue_t aq = cap->audio_queue;
    cap->stream = nil;
    cap->delegate = nil;
    cap->queue = NULL;
    cap->audio_queue = NULL;
    cap->started = 0;
    if (cap->pending_pb != NULL) {
        CVPixelBufferRelease(cap->pending_pb);
        cap->pending_pb = NULL;
    }
    pthread_cond_broadcast(&cap->cond);
    pthread_mutex_unlock(&cap->mu);

    pthread_mutex_lock(&cap->audio_mu);
    cap->audio_stopped = 1;
    cap->audio_count = 0;
    cap->audio_accum_frames = 0;
    pthread_cond_broadcast(&cap->audio_cond);
    pthread_mutex_unlock(&cap->audio_mu);

    @autoreleasepool {
        if (stream != nil) {
            dispatch_semaphore_t sem = dispatch_semaphore_create(0);
            [stream stopCaptureWithCompletionHandler:^(NSError *err) {
                (void)err;
                dispatch_semaphore_signal(sem);
            }];
            dispatch_semaphore_wait(sem, dispatch_time(DISPATCH_TIME_NOW, (int64_t)(2 * NSEC_PER_SEC)));
            dispatch_release(sem);
            [stream release];
        }
        if (delegate != nil) {
            delegate->owner = NULL;
            [delegate release];
        }
        if (q != NULL) {
            dispatch_release(q);
        }
        if (aq != NULL) {
            dispatch_release(aq);
        }
    }
}

void sck_capture_destroy(SCKCaptureHandle *cap) {
    if (!cap) return;
    sck_capture_stop(cap);
    pthread_cond_destroy(&cap->audio_cond);
    pthread_mutex_destroy(&cap->audio_mu);
    pthread_cond_destroy(&cap->cond);
    pthread_mutex_destroy(&cap->mu);
    free(cap);
}

int32_t sck_capture_audio_enabled(SCKCaptureHandle *cap) {
    if (!cap) return 0;
    return cap->capture_audio;
}

int32_t sck_capture_shows_cursor(SCKCaptureHandle *cap) {
    if (!cap) return 1;
    return cap->hide_remote_cursor ? 0 : 1;
}

int32_t sck_capture_wait_audio(
    SCKCaptureHandle *cap,
    int32_t timeout_ms,
    uint8_t *out_pcm,
    int32_t out_cap,
    uint64_t *out_ts_us
) {
    if (!cap || !cap->capture_audio || !out_pcm || out_cap < SCK_AUDIO_FRAME_BYTES) {
        return -1;
    }

    pthread_mutex_lock(&cap->audio_mu);
    if (cap->audio_count == 0 && !cap->audio_stopped && timeout_ms > 0) {
        struct timeval tv;
        gettimeofday(&tv, NULL);
        struct timespec ts;
        uint64_t add_ns = (uint64_t)timeout_ms * 1000000ULL;
        uint64_t nsec = (uint64_t)tv.tv_usec * 1000ULL + add_ns;
        ts.tv_sec = tv.tv_sec + (time_t)(nsec / 1000000000ULL);
        ts.tv_nsec = (long)(nsec % 1000000000ULL);

        while (cap->audio_count == 0 && !cap->audio_stopped) {
            int rc = pthread_cond_timedwait(&cap->audio_cond, &cap->audio_mu, &ts);
            if (rc == ETIMEDOUT) {
                break;
            }
        }
    }

    if (cap->audio_count == 0) {
        int32_t stopped = cap->audio_stopped;
        pthread_mutex_unlock(&cap->audio_mu);
        return stopped ? -1 : 0;
    }

    SCKAudioSlot *slot = &cap->audio_ring[cap->audio_head];
    memcpy(out_pcm, slot->pcm, SCK_AUDIO_FRAME_BYTES);
    if (out_ts_us) {
        *out_ts_us = slot->ts_us;
    }
    cap->audio_head = (cap->audio_head + 1) % SCK_AUDIO_RING_SLOTS;
    cap->audio_count--;
    pthread_mutex_unlock(&cap->audio_mu);
    return SCK_AUDIO_FRAME_BYTES;
}

int32_t sck_capture_width(SCKCaptureHandle *cap) {
    if (!cap) return 0;
    pthread_mutex_lock(&cap->mu);
    int32_t w = cap->actual_width;
    pthread_mutex_unlock(&cap->mu);
    return w;
}

int32_t sck_capture_height(SCKCaptureHandle *cap) {
    if (!cap) return 0;
    pthread_mutex_lock(&cap->mu);
    int32_t h = cap->actual_height;
    pthread_mutex_unlock(&cap->mu);
    return h;
}

int32_t sck_capture_wait_frame(SCKCaptureHandle *cap, int32_t timeout_ms, SCKCapturedFrame *out) {
    if (!cap || !out) return -1;
    memset(out, 0, sizeof(*out));

    pthread_mutex_lock(&cap->mu);
    if (cap->pending_pb == NULL && !cap->stopped && timeout_ms > 0) {
        struct timeval tv;
        gettimeofday(&tv, NULL);
        struct timespec ts;
        uint64_t add_ns = (uint64_t)timeout_ms * 1000000ULL;
        uint64_t nsec = (uint64_t)tv.tv_usec * 1000ULL + add_ns;
        ts.tv_sec = tv.tv_sec + (time_t)(nsec / 1000000000ULL);
        ts.tv_nsec = (long)(nsec % 1000000000ULL);

        while (cap->pending_pb == NULL && !cap->stopped) {
            int rc = pthread_cond_timedwait(&cap->cond, &cap->mu, &ts);
            if (rc == ETIMEDOUT) {
                break;
            }
        }
    }

    if (cap->pending_pb == NULL) {
        int32_t stopped = cap->stopped;
        pthread_mutex_unlock(&cap->mu);
        return stopped ? -1 : 0;
    }

    CVPixelBufferRef pb = cap->pending_pb;
    uint64_t ts_ns = cap->pending_ts_ns;
    out->pixel_buffer = (void *)pb;
    out->width = cap->actual_width;
    out->height = cap->actual_height;
    out->dirty_pct = cap->pending_dirty_pct;
    out->dirty_rects = cap->pending_dirty_rects;
    out->has_dirty = cap->pending_has_dirty;
    cap->pending_pb = NULL;
    pthread_mutex_unlock(&cap->mu);

    uint64_t now_ns = sck_monotonic_now_ns();
    out->grab_us = (now_ns > ts_ns) ? (uint32_t)((now_ns - ts_ns) / 1000ULL) : 0;
    return 1;
}

// ============================================================================
// CoreGraphics HID Input Injection (strictly gated by AXIsProcessTrusted())
// ============================================================================

struct CGInputHandle {
    pthread_mutex_t mu;
    CGEventSourceRef source;
    uint32_t pressed_buttons; // bit 0=left, bit 1=middle, bit 2=right
    CGEventFlags mod_flags;
    CGPoint last_pt;
};

static double clamp01(double v) {
    if (isnan(v) || isinf(v) || v < 0.0) return 0.0;
    if (v > 1.0) return 1.0;
    return v;
}

static CGPoint map_norm_point(double nx, double ny) {
    CGRect bounds = CGDisplayBounds(CGMainDisplayID());
    return CGPointMake(
        bounds.origin.x + clamp01(nx) * bounds.size.width,
        bounds.origin.y + clamp01(ny) * bounds.size.height
    );
}

// Maps X11 keysym (as sent by pulse-video-client.js) to macOS virtual keycode (HIToolbox/Events.h).
// Returns -1 if keysym is not directly mapped (caller falls back to Unicode injection).
static int x11_keysym_to_macos_keycode(uint32_t ks, int *is_modifier, CGEventFlags *mod_bit) {
    *is_modifier = 0;
    *mod_bit = 0;

    switch (ks) {
        // Special keys
        case 0xff08: return 0x33; // Backspace
        case 0xff09: return 0x30; // Tab
        case 0xff0d: return 0x24; // Return / Enter
        case 0xff1b: return 0x35; // Escape
        case 0xffff: return 0x75; // Forward Delete
        case 0xff50: return 0x73; // Home
        case 0xff51: return 0x7B; // Left
        case 0xff52: return 0x7E; // Up
        case 0xff53: return 0x7C; // Right
        case 0xff54: return 0x7D; // Down
        case 0xff55: return 0x74; // PageUp
        case 0xff56: return 0x79; // PageDown
        case 0xff57: return 0x77; // End
        // Function keys
        case 0xffbe: return 0x7A; // F1
        case 0xffbf: return 0x78; // F2
        case 0xffc0: return 0x63; // F3
        case 0xffc1: return 0x76; // F4
        case 0xffc2: return 0x60; // F5
        case 0xffc3: return 0x61; // F6
        case 0xffc4: return 0x62; // F7
        case 0xffc5: return 0x64; // F8
        case 0xffc6: return 0x65; // F9
        case 0xffc7: return 0x6D; // F10
        case 0xffc8: return 0x67; // F11
        case 0xffc9: return 0x6F; // F12
        // Modifiers
        case 0xffe1: *is_modifier = 1; *mod_bit = kCGEventFlagMaskShift;     return 0x38; // Shift_L
        case 0xffe2: *is_modifier = 1; *mod_bit = kCGEventFlagMaskShift;     return 0x3C; // Shift_R
        case 0xffe3: *is_modifier = 1; *mod_bit = kCGEventFlagMaskControl;   return 0x3B; // Control_L
        case 0xffe4: *is_modifier = 1; *mod_bit = kCGEventFlagMaskControl;   return 0x3E; // Control_R
        case 0xffe9: *is_modifier = 1; *mod_bit = kCGEventFlagMaskAlternate; return 0x3A; // Alt_L
        case 0xffea: *is_modifier = 1; *mod_bit = kCGEventFlagMaskAlternate; return 0x3D; // Alt_R
        case 0xffeb: *is_modifier = 1; *mod_bit = kCGEventFlagMaskCommand;   return 0x37; // Meta/Super_L
        case 0xffec: *is_modifier = 1; *mod_bit = kCGEventFlagMaskCommand;   return 0x36; // Meta/Super_R
        // ASCII letters (lowercase and uppercase share US ANSI keycode)
        case 'a': case 'A': return 0x00;
        case 's': case 'S': return 0x01;
        case 'd': case 'D': return 0x02;
        case 'f': case 'F': return 0x03;
        case 'h': case 'H': return 0x04;
        case 'g': case 'G': return 0x05;
        case 'z': case 'Z': return 0x06;
        case 'x': case 'X': return 0x07;
        case 'c': case 'C': return 0x08;
        case 'v': case 'V': return 0x09;
        case 'b': case 'B': return 0x0B;
        case 'q': case 'Q': return 0x0C;
        case 'w': case 'W': return 0x0D;
        case 'e': case 'E': return 0x0E;
        case 'r': case 'R': return 0x0F;
        case 'y': case 'Y': return 0x10;
        case 't': case 'T': return 0x11;
        case 'o': case 'O': return 0x1F;
        case 'u': case 'U': return 0x20;
        case 'i': case 'I': return 0x22;
        case 'p': case 'P': return 0x23;
        case 'l': case 'L': return 0x25;
        case 'j': case 'J': return 0x26;
        case 'k': case 'K': return 0x28;
        case 'n': case 'N': return 0x2D;
        case 'm': case 'M': return 0x2E;
        // Digits & common punctuation
        case '1': case '!': return 0x12;
        case '2': case '@': return 0x13;
        case '3': case '#': return 0x14;
        case '4': case '$': return 0x15;
        case '5': case '%': return 0x17;
        case '6': case '^': return 0x16;
        case '7': case '&': return 0x1A;
        case '8': case '*': return 0x1C;
        case '9': case '(': return 0x19;
        case '0': case ')': return 0x1D;
        case '-': case '_': return 0x1B;
        case '=': case '+': return 0x18;
        case '[': case '{': return 0x21;
        case ']': case '}': return 0x1E;
        case '\\': case '|': return 0x2A;
        case ';': case ':': return 0x29;
        case '\'': case '"': return 0x27;
        case ',': case '<': return 0x2B;
        case '.': case '>': return 0x2F;
        case '/': case '?': return 0x2C;
        case '`': case '~': return 0x32;
        case ' ': return 0x31;
        default: return -1;
    }
}

CGInputHandle *cg_input_create(void) {
    CGInputHandle *inp = (CGInputHandle *)calloc(1, sizeof(CGInputHandle));
    if (!inp) return NULL;
    pthread_mutex_init(&inp->mu, NULL);
    inp->source = CGEventSourceCreate(kCGEventSourceStateHIDSystemState);
    CGRect b = CGDisplayBounds(CGMainDisplayID());
    inp->last_pt = CGPointMake(b.origin.x + b.size.width * 0.5, b.origin.y + b.size.height * 0.5);
    return inp;
}

void cg_input_destroy(CGInputHandle *inp) {
    if (!inp) return;
    cg_input_release_all(inp);
    pthread_mutex_lock(&inp->mu);
    if (inp->source) {
        CFRelease(inp->source);
        inp->source = NULL;
    }
    pthread_mutex_unlock(&inp->mu);
    pthread_mutex_destroy(&inp->mu);
    free(inp);
}

void cg_input_move(CGInputHandle *inp, double nx, double ny) {
    if (!inp || !AXIsProcessTrusted()) return;
    pthread_mutex_lock(&inp->mu);
    CGPoint pt = map_norm_point(nx, ny);
    inp->last_pt = pt;

    CGEventType ev_type = kCGEventMouseMoved;
    CGMouseButton btn = kCGMouseButtonLeft;
    if (inp->pressed_buttons & 1u) {
        ev_type = kCGEventLeftMouseDragged;
        btn = kCGMouseButtonLeft;
    } else if (inp->pressed_buttons & 4u) {
        ev_type = kCGEventRightMouseDragged;
        btn = kCGMouseButtonRight;
    } else if (inp->pressed_buttons & 2u) {
        ev_type = kCGEventOtherMouseDragged;
        btn = kCGMouseButtonCenter;
    }

    CGEventRef ev = CGEventCreateMouseEvent(inp->source, ev_type, pt, btn);
    if (ev) {
        CGEventSetFlags(ev, inp->mod_flags);
        CGEventPost(kCGHIDEventTap, ev);
        CFRelease(ev);
    }
    pthread_mutex_unlock(&inp->mu);
}

void cg_input_button(CGInputHandle *inp, uint8_t button, int32_t down, double nx, double ny) {
    if (!inp || !AXIsProcessTrusted()) return;
    pthread_mutex_lock(&inp->mu);
    CGPoint pt = map_norm_point(nx, ny);
    inp->last_pt = pt;

    CGEventType ev_type;
    CGMouseButton cg_btn;
    uint32_t bit;
    // Pulse wire convention: 1=left, 2=middle, 3=right.
    if (button == 3) {
        ev_type = down ? kCGEventRightMouseDown : kCGEventRightMouseUp;
        cg_btn = kCGMouseButtonRight;
        bit = 4u;
    } else if (button == 2) {
        ev_type = down ? kCGEventOtherMouseDown : kCGEventOtherMouseUp;
        cg_btn = kCGMouseButtonCenter;
        bit = 2u;
    } else {
        ev_type = down ? kCGEventLeftMouseDown : kCGEventLeftMouseUp;
        cg_btn = kCGMouseButtonLeft;
        bit = 1u;
    }

    if (down) {
        inp->pressed_buttons |= bit;
    } else {
        inp->pressed_buttons &= ~bit;
    }

    CGEventRef ev = CGEventCreateMouseEvent(inp->source, ev_type, pt, cg_btn);
    if (ev) {
        CGEventSetFlags(ev, inp->mod_flags);
        CGEventPost(kCGHIDEventTap, ev);
        CFRelease(ev);
    }
    pthread_mutex_unlock(&inp->mu);
}

void cg_input_wheel(CGInputHandle *inp, int32_t dx, int32_t dy) {
    if (!inp || !AXIsProcessTrusted()) return;
    pthread_mutex_lock(&inp->mu);
    CGEventRef ev = CGEventCreateScrollWheelEvent(
        inp->source,
        kCGScrollEventUnitLine,
        2,
        -dy,
        -dx
    );
    if (ev) {
        CGEventSetFlags(ev, inp->mod_flags);
        CGEventPost(kCGHIDEventTap, ev);
        CFRelease(ev);
    }
    pthread_mutex_unlock(&inp->mu);
}

void cg_input_wheel_pixels(CGInputHandle *inp, int32_t has_pos, double nx, double ny, double dx, double dy) {
    if (!inp || !AXIsProcessTrusted()) return;
    pthread_mutex_lock(&inp->mu);
    if (has_pos) {
        CGPoint pt = map_norm_point(nx, ny);
        inp->last_pt = pt;
        CGEventRef mv = CGEventCreateMouseEvent(inp->source, kCGEventMouseMoved, pt, kCGMouseButtonLeft);
        if (mv) {
            CGEventSetFlags(mv, inp->mod_flags);
            CGEventPost(kCGHIDEventTap, mv);
            CFRelease(mv);
        }
    }
    if (isnan(dx) || isinf(dx)) dx = 0.0;
    if (isnan(dy) || isinf(dy)) dy = 0.0;
    int32_t wy = (int32_t)llround(-dy);
    int32_t wx = (int32_t)llround(-dx);
    if (wy > 500) wy = 500;
    if (wy < -500) wy = -500;
    if (wx > 500) wx = 500;
    if (wx < -500) wx = -500;

    CGEventRef ev = CGEventCreateScrollWheelEvent(
        inp->source,
        kCGScrollEventUnitPixel,
        2,
        wy,
        wx
    );
    if (ev) {
        CGEventSetFlags(ev, inp->mod_flags);
        CGEventPost(kCGHIDEventTap, ev);
        CFRelease(ev);
    }
    pthread_mutex_unlock(&inp->mu);
}

void cg_input_key(CGInputHandle *inp, uint32_t keysym, int32_t down) {
    if (!inp || !AXIsProcessTrusted()) return;
    pthread_mutex_lock(&inp->mu);

    int is_mod = 0;
    CGEventFlags mod_bit = 0;
    int vk = x11_keysym_to_macos_keycode(keysym, &is_mod, &mod_bit);

    if (is_mod) {
        if (down) {
            inp->mod_flags |= mod_bit;
        } else {
            inp->mod_flags &= ~mod_bit;
        }
        CGEventRef ev = CGEventCreateKeyboardEvent(inp->source, (CGKeyCode)vk, down ? true : false);
        if (ev) {
            CGEventSetType(ev, kCGEventFlagsChanged);
            CGEventSetFlags(ev, inp->mod_flags);
            CGEventPost(kCGHIDEventTap, ev);
            CFRelease(ev);
        }
        pthread_mutex_unlock(&inp->mu);
        return;
    }

    if (vk >= 0) {
        CGEventRef ev = CGEventCreateKeyboardEvent(inp->source, (CGKeyCode)vk, down ? true : false);
        if (ev) {
            CGEventSetFlags(ev, inp->mod_flags);
            CGEventPost(kCGHIDEventTap, ev);
            CFRelease(ev);
        }
        pthread_mutex_unlock(&inp->mu);
        return;
    }

    // Unicode fallback for non-ANSI keysyms (0x01000000 + Unicode codepoint).
    uint32_t cp = (keysym > 0x01000000u) ? (keysym - 0x01000000u) : keysym;
    if (cp >= 0x20 && cp <= 0xFFFF) {
        UniChar uc = (UniChar)cp;
        CGEventRef ev = CGEventCreateKeyboardEvent(inp->source, 0, down ? true : false);
        if (ev) {
            CGEventSetFlags(ev, inp->mod_flags);
            CGEventKeyboardSetUnicodeString(ev, 1, &uc);
            CGEventPost(kCGHIDEventTap, ev);
            CFRelease(ev);
        }
    }
    pthread_mutex_unlock(&inp->mu);
}

void cg_input_paste(CGInputHandle *inp, const char *utf8_text) {
    if (!inp || !utf8_text || !utf8_text[0] || !AXIsProcessTrusted()) return;
    @autoreleasepool {
        NSString *str = [NSString stringWithUTF8String:utf8_text];
        if (!str || [str length] == 0) return;
        NSUInteger len = [str length];
        pthread_mutex_lock(&inp->mu);
        // Inject in small chunks of up to 16 UTF-16 units per CGEvent.
        UniChar chunk[16];
        NSUInteger idx = 0;
        while (idx < len) {
            NSUInteger n = len - idx;
            if (n > 16) n = 16;
            [str getCharacters:chunk range:NSMakeRange(idx, n)];
            CGEventRef downEv = CGEventCreateKeyboardEvent(inp->source, 0, true);
            CGEventRef upEv = CGEventCreateKeyboardEvent(inp->source, 0, false);
            if (downEv) {
                CGEventKeyboardSetUnicodeString(downEv, (UniCharCount)n, chunk);
                CGEventPost(kCGHIDEventTap, downEv);
                CFRelease(downEv);
            }
            if (upEv) {
                CGEventKeyboardSetUnicodeString(upEv, (UniCharCount)n, chunk);
                CGEventPost(kCGHIDEventTap, upEv);
                CFRelease(upEv);
            }
            idx += n;
        }
        pthread_mutex_unlock(&inp->mu);
    }
}

void cg_input_release_all(CGInputHandle *inp) {
    if (!inp) return;
    pthread_mutex_lock(&inp->mu);
    if (AXIsProcessTrusted() && inp->pressed_buttons != 0) {
        if (inp->pressed_buttons & 1u) {
            CGEventRef ev = CGEventCreateMouseEvent(inp->source, kCGEventLeftMouseUp, inp->last_pt, kCGMouseButtonLeft);
            if (ev) { CGEventPost(kCGHIDEventTap, ev); CFRelease(ev); }
        }
        if (inp->pressed_buttons & 2u) {
            CGEventRef ev = CGEventCreateMouseEvent(inp->source, kCGEventOtherMouseUp, inp->last_pt, kCGMouseButtonCenter);
            if (ev) { CGEventPost(kCGHIDEventTap, ev); CFRelease(ev); }
        }
        if (inp->pressed_buttons & 4u) {
            CGEventRef ev = CGEventCreateMouseEvent(inp->source, kCGEventRightMouseUp, inp->last_pt, kCGMouseButtonRight);
            if (ev) { CGEventPost(kCGHIDEventTap, ev); CFRelease(ev); }
        }
    }
    inp->pressed_buttons = 0;
    inp->mod_flags = 0;
    pthread_mutex_unlock(&inp->mu);
}
