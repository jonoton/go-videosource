#ifndef GO_VIDEOSOURCE_AV_COMPAT_H
#define GO_VIDEOSOURCE_AV_COMPAT_H

#include <libavcodec/avcodec.h>
#include <libavformat/avformat.h>
#include <libavutil/audio_fifo.h>
#include <libavutil/avutil.h>
#include <libavutil/channel_layout.h>
#include <libavutil/dict.h>
#include <libavutil/error.h>
#include <libavutil/imgutils.h>
#include <libavutil/mathematics.h>
#include <libavutil/opt.h>
#include <libavutil/samplefmt.h>
#include <libavutil/time.h>
#include <libswresample/swresample.h>
#include <libswscale/swscale.h>

#if LIBAVCODEC_VERSION_INT < AV_VERSION_INT(59, 24, 100)
#error "go-videosource requires FFmpeg 5.1+ (libavcodec >= 59.24.100) for AVChannelLayout API"
#endif

// Helper compatible with FFmpeg 5.1, 6, 7, and 8 for checking supported encoder sample formats.
static inline enum AVSampleFormat av_pick_encoder_sample_fmt(const AVCodecContext *ctx,
                                                             const AVCodec *codec,
                                                             enum AVSampleFormat preferred) {
#if LIBAVCODEC_VERSION_INT >= AV_VERSION_INT(61, 13, 100)
    const enum AVSampleFormat *fmts = NULL;
    int num_fmts = 0;
    if (avcodec_get_supported_config(ctx, codec, AV_CODEC_CONFIG_SAMPLE_FORMAT, 0,
                                     (const void **)&fmts, &num_fmts) >= 0 &&
        fmts != NULL && num_fmts > 0) {
        for (int i = 0; i < num_fmts; i++) {
            if (fmts[i] == preferred) {
                return preferred;
            }
        }
        return fmts[0];
    }
    return preferred;
#else
    (void)ctx;
    if (codec->sample_fmts != NULL) {
        for (const enum AVSampleFormat *p = codec->sample_fmts; *p != AV_SAMPLE_FMT_NONE; p++) {
            if (*p == preferred) {
                return preferred;
            }
        }
        return codec->sample_fmts[0];
    }
    return preferred;
#endif
}

// Helper compatible with FFmpeg 5.1, 6, 7, and 8 for picking closest supported encoder sample rate.
static inline int av_pick_encoder_sample_rate(const AVCodecContext *ctx,
                                              const AVCodec *codec,
                                              int target_rate) {
#if LIBAVCODEC_VERSION_INT >= AV_VERSION_INT(61, 13, 100)
    const int *rates = NULL;
    int num_rates = 0;
    if (avcodec_get_supported_config(ctx, codec, AV_CODEC_CONFIG_SAMPLE_RATE, 0,
                                     (const void **)&rates, &num_rates) >= 0 &&
        rates != NULL && num_rates > 0) {
        int best = rates[0];
        int best_diff = abs(best - target_rate);
        for (int i = 1; i < num_rates; i++) {
            if (rates[i] == target_rate) {
                return target_rate;
            }
            int d = abs(rates[i] - target_rate);
            if (d < best_diff) {
                best = rates[i];
                best_diff = d;
            }
        }
        return best;
    }
    return target_rate;
#else
    (void)ctx;
    if (codec->supported_samplerates != NULL) {
        int best = codec->supported_samplerates[0];
        int best_diff = abs(best - target_rate);
        for (const int *p = codec->supported_samplerates; *p != 0; p++) {
            if (*p == target_rate) {
                return target_rate;
            }
            int d = abs(*p - target_rate);
            if (d < best_diff) {
                best = *p;
                best_diff = d;
            }
        }
        return best;
    }
    return target_rate;
#endif
}

// Helper compatible with FFmpeg 5.1, 6, 7, and 8 for picking a software pixel format supported by a video encoder.
static inline enum AVPixelFormat av_pick_encoder_pix_fmt(const AVCodecContext *ctx,
                                                         const AVCodec *codec,
                                                         enum AVPixelFormat preferred,
                                                         enum AVPixelFormat fallback) {
#if LIBAVCODEC_VERSION_INT >= AV_VERSION_INT(61, 13, 100)
    const enum AVPixelFormat *fmts = NULL;
    int num_fmts = 0;
    if (avcodec_get_supported_config(ctx, codec, AV_CODEC_CONFIG_PIX_FORMAT, 0,
                                     (const void **)&fmts, &num_fmts) >= 0 &&
        fmts != NULL && num_fmts > 0) {
        for (int i = 0; i < num_fmts; i++) {
            if (fmts[i] == preferred) {
                return preferred;
            }
        }
        for (int i = 0; i < num_fmts; i++) {
            if (fmts[i] == fallback) {
                return fallback;
            }
        }
        for (int i = 0; i < num_fmts; i++) {
            if (fmts[i] == AV_PIX_FMT_YUV420P || fmts[i] == AV_PIX_FMT_NV12 || fmts[i] == AV_PIX_FMT_YUVJ420P) {
                return fmts[i];
            }
        }
        return AV_PIX_FMT_NONE;
    }
    return preferred;
#else
    (void)ctx;
    if (codec->pix_fmts != NULL) {
        for (const enum AVPixelFormat *p = codec->pix_fmts; *p != AV_PIX_FMT_NONE; p++) {
            if (*p == preferred) {
                return preferred;
            }
        }
        for (const enum AVPixelFormat *p = codec->pix_fmts; *p != AV_PIX_FMT_NONE; p++) {
            if (*p == fallback) {
                return fallback;
            }
        }
        for (const enum AVPixelFormat *p = codec->pix_fmts; *p != AV_PIX_FMT_NONE; p++) {
            if (*p == AV_PIX_FMT_YUV420P || *p == AV_PIX_FMT_NV12 || *p == AV_PIX_FMT_YUVJ420P) {
                return *p;
            }
        }
        return AV_PIX_FMT_NONE;
    }
    return preferred;
#endif
}

#endif // GO_VIDEOSOURCE_AV_COMPAT_H
