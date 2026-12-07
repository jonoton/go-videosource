#include "av_reader.h"
#include "av_compat.h"

#include <stdlib.h>
#include <string.h>
#include <stdio.h>

struct av_reader_t {
    AVFormatContext *fmt_ctx;
    int video_stream_idx;
    int audio_stream_idx;

    AVCodecContext *video_dec_ctx;
    AVCodecContext *audio_dec_ctx;

    struct SwsContext *sws_ctx;
    int sws_width;
    int sws_height;
    enum AVPixelFormat sws_src_fmt;
    uint8_t *bgr_buf;
    int bgr_buf_size;

    struct SwrContext *swr_ctx;
    int swr_in_rate;
    enum AVSampleFormat swr_in_fmt;
    AVChannelLayout swr_in_layout;
    int out_sample_rate;
    int out_channels;
    uint8_t *pcm_buf;
    int pcm_buf_cap;

    AVPacket *pkt;
    AVFrame *video_frame;
    AVFrame *audio_frame;

    int64_t timeout_us;
    int64_t deadline_us;
    int abort_flag;

    int has_base_pts;
    int64_t base_pts_us;

    int has_video_pts;
    int64_t last_video_pts_us;

    int has_audio_pts;
    int64_t last_audio_pts_us;
    int64_t audio_timeline_base_us;
    int64_t audio_timeline_samples;

    int audio_offset_checked;
    int64_t audio_pts_offset_us;

    int pending_video_drain;
    int pending_audio_drain;
    int has_pending_pkt;
    int eof_reached;
    int flushed_video;
    int flushed_audio;
};

static int normalize_sample_rate(int rate) {
    if (rate <= 0) return 48000;
    if (rate <= 16000) return 16000;
    if (rate <= 24000) return 24000;
    if (rate <= 32000) return 32000;
    if (rate <= 44100) return 44100;
    return 48000;
}

static int normalize_channels(int ch) {
    return ch <= 1 ? 1 : 2;
}

static int ensure_audio_swr(av_reader_t *r,
                            int in_rate,
                            enum AVSampleFormat in_fmt,
                            const AVChannelLayout *in_layout_src) {
    if (!r || in_rate <= 0 || in_fmt == AV_SAMPLE_FMT_NONE) {
        return -1;
    }

    AVChannelLayout eff_in = {0};
    if (in_layout_src && in_layout_src->nb_channels > 0 &&
        in_layout_src->order != AV_CHANNEL_ORDER_UNSPEC) {
        if (av_channel_layout_copy(&eff_in, in_layout_src) < 0) {
            return -1;
        }
    } else {
        int ch = (in_layout_src && in_layout_src->nb_channels > 0) ? in_layout_src->nb_channels : 1;
        av_channel_layout_default(&eff_in, ch);
    }

    if (r->swr_ctx &&
        r->swr_in_rate == in_rate &&
        r->swr_in_fmt == in_fmt &&
        av_channel_layout_compare(&r->swr_in_layout, &eff_in) == 0) {
        av_channel_layout_uninit(&eff_in);
        return 0;
    }

    if (r->out_sample_rate <= 0) {
        r->out_sample_rate = normalize_sample_rate(in_rate);
    }
    if (r->out_channels <= 0) {
        r->out_channels = normalize_channels(eff_in.nb_channels);
    }

    AVChannelLayout out_layout = {0};
    av_channel_layout_default(&out_layout, r->out_channels);

    struct SwrContext *swr = NULL;
    int ret = swr_alloc_set_opts2(&swr,
                                  &out_layout, AV_SAMPLE_FMT_S16, r->out_sample_rate,
                                  &eff_in, in_fmt, in_rate,
                                  0, NULL);
    av_channel_layout_uninit(&out_layout);
    if (ret < 0 || !swr || swr_init(swr) < 0) {
        if (swr) swr_free(&swr);
        av_channel_layout_uninit(&eff_in);
        return -1;
    }

    if (r->swr_ctx) {
        swr_free(&r->swr_ctx);
    }
    av_channel_layout_uninit(&r->swr_in_layout);
    if (av_channel_layout_copy(&r->swr_in_layout, &eff_in) < 0) {
        swr_free(&swr);
        av_channel_layout_uninit(&eff_in);
        return -1;
    }
    av_channel_layout_uninit(&eff_in);

    r->swr_ctx = swr;
    r->swr_in_rate = in_rate;
    r->swr_in_fmt = in_fmt;
    return 0;
}

static void set_err(char *err_buf, int err_buf_len, const char *prefix, int av_err) {
    if (!err_buf || err_buf_len <= 0) return;
    if (av_err < 0) {
        char av_msg[128];
        av_strerror(av_err, av_msg, sizeof(av_msg));
        snprintf(err_buf, (size_t)err_buf_len, "%s: %s", prefix, av_msg);
    } else {
        snprintf(err_buf, (size_t)err_buf_len, "%s", prefix);
    }
}

static int interrupt_cb(void *opaque) {
    av_reader_t *r = (av_reader_t *)opaque;
    if (!r) return 0;
    if (__atomic_load_n(&r->abort_flag, __ATOMIC_SEQ_CST) != 0) {
        return 1;
    }
    int64_t dl = __atomic_load_n(&r->deadline_us, __ATOMIC_SEQ_CST);
    if (dl > 0 && av_gettime_relative() > dl) {
        return 1;
    }
    return 0;
}

static void set_deadline(av_reader_t *r, int64_t timeout_us) {
    if (timeout_us > 0) {
        __atomic_store_n(&r->deadline_us, av_gettime_relative() + timeout_us, __ATOMIC_SEQ_CST);
    } else {
        __atomic_store_n(&r->deadline_us, 0, __ATOMIC_SEQ_CST);
    }
}

static void parse_capture_options(const char *options_str, AVDictionary **opts) {
    if (!options_str || options_str[0] == '\0') return;
    char *dup = av_strdup(options_str);
    if (!dup) return;

    char *saveptr = NULL;
    char *pair = strtok_r(dup, "|", &saveptr);
    while (pair != NULL) {
        char *sep = strchr(pair, ';');
        if (sep != NULL) {
            *sep = '\0';
            const char *key = pair;
            const char *val = sep + 1;
            if (key[0] != '\0') {
                // Map legacy OpenCV/FFmpeg4 stimeout to FFmpeg 5+ timeout
                if (strcmp(key, "stimeout") == 0) {
                    av_dict_set(opts, "timeout", val, 0);
                } else {
                    av_dict_set(opts, key, val, 0);
                }
            }
        }
        pair = strtok_r(NULL, "|", &saveptr);
    }
    av_free(dup);
}

static int is_rtsp_url(const char *url) {
    if (!url) return 0;
    return (strncmp(url, "rtsp://", 7) == 0 || strncmp(url, "rtsps://", 8) == 0);
}

static int64_t stream_pts_to_us(AVStream *st, int64_t pts) {
    AVRational us_tb = {1, 1000000};
    return av_rescale_q(pts, st->time_base, us_tb);
}

static void anchor_base_pts(av_reader_t *r, int64_t raw_pts_us) {
    if (!r->has_base_pts) {
        r->base_pts_us = raw_pts_us;
        r->has_base_pts = 1;
    }
}

av_reader_t *av_reader_open(const char *url,
                            const char *options_str,
                            int timeout_ms,
                            int enable_audio,
                            char *err_buf,
                            int err_buf_len) {
    if (!url || url[0] == '\0') {
        set_err(err_buf, err_buf_len, "empty url", 0);
        return NULL;
    }

    av_reader_t *r = (av_reader_t *)calloc(1, sizeof(av_reader_t));
    if (!r) {
        set_err(err_buf, err_buf_len, "out of memory", 0);
        return NULL;
    }
    r->video_stream_idx = -1;
    r->audio_stream_idx = -1;
    r->sws_src_fmt = AV_PIX_FMT_NONE;
    r->swr_in_fmt = AV_SAMPLE_FMT_NONE;
    if (timeout_ms > 0) {
        r->timeout_us = (int64_t)timeout_ms * 1000LL;
    }

    r->fmt_ctx = avformat_alloc_context();
    if (!r->fmt_ctx) {
        set_err(err_buf, err_buf_len, "avformat_alloc_context failed", 0);
        av_reader_close(r);
        return NULL;
    }
    r->fmt_ctx->interrupt_callback.callback = interrupt_cb;
    r->fmt_ctx->interrupt_callback.opaque = r;

    AVDictionary *opts = NULL;
    if (timeout_ms > 0 && is_rtsp_url(url)) {
        char tb[32];
        snprintf(tb, sizeof(tb), "%lld", (long long)((int64_t)timeout_ms * 1000LL));
        av_dict_set(&opts, "timeout", tb, 0);
    }
    parse_capture_options(options_str, &opts);

    // Give open + stream probing slightly more headroom than per-read timeout
    int64_t open_timeout_us = r->timeout_us;
    if (open_timeout_us > 0 && open_timeout_us < 5000000LL) {
        open_timeout_us = 5000000LL;
    }
    set_deadline(r, open_timeout_us);

    int ret = avformat_open_input(&r->fmt_ctx, url, NULL, &opts);
    av_dict_free(&opts);
    if (ret < 0) {
        set_err(err_buf, err_buf_len, "avformat_open_input failed", ret);
        av_reader_close(r);
        return NULL;
    }

    set_deadline(r, open_timeout_us);
    ret = avformat_find_stream_info(r->fmt_ctx, NULL);
    set_deadline(r, 0);
    if (ret < 0) {
        set_err(err_buf, err_buf_len, "avformat_find_stream_info failed", ret);
        av_reader_close(r);
        return NULL;
    }

    // Open video stream
    const AVCodec *vdec = NULL;
    ret = av_find_best_stream(r->fmt_ctx, AVMEDIA_TYPE_VIDEO, -1, -1, &vdec, 0);
    if (ret < 0 || !vdec) {
        set_err(err_buf, err_buf_len, "no video stream found", ret);
        av_reader_close(r);
        return NULL;
    }
    r->video_stream_idx = ret;

    r->video_dec_ctx = avcodec_alloc_context3(vdec);
    if (!r->video_dec_ctx) {
        set_err(err_buf, err_buf_len, "video avcodec_alloc_context3 failed", 0);
        av_reader_close(r);
        return NULL;
    }
    ret = avcodec_parameters_to_context(r->video_dec_ctx, r->fmt_ctx->streams[r->video_stream_idx]->codecpar);
    if (ret < 0) {
        set_err(err_buf, err_buf_len, "video avcodec_parameters_to_context failed", ret);
        av_reader_close(r);
        return NULL;
    }
    r->video_dec_ctx->thread_count = 0; // auto
    ret = avcodec_open2(r->video_dec_ctx, vdec, NULL);
    if (ret < 0) {
        set_err(err_buf, err_buf_len, "video avcodec_open2 failed", ret);
        av_reader_close(r);
        return NULL;
    }

    // Optionally open audio stream (non-fatal if absent or unsupported)
    if (enable_audio) {
        const AVCodec *adec = NULL;
        int aidx = av_find_best_stream(r->fmt_ctx, AVMEDIA_TYPE_AUDIO, -1, -1, &adec, 0);
        if (aidx >= 0 && adec != NULL) {
            AVCodecContext *actx = avcodec_alloc_context3(adec);
            if (actx != NULL) {
                if (avcodec_parameters_to_context(actx, r->fmt_ctx->streams[aidx]->codecpar) >= 0 &&
                    avcodec_open2(actx, adec, NULL) >= 0) {
                    int in_rate = actx->sample_rate > 0 ? actx->sample_rate : 16000;
                    int in_ch = actx->ch_layout.nb_channels > 0 ? actx->ch_layout.nb_channels : 1;
                    r->out_sample_rate = normalize_sample_rate(in_rate);
                    r->out_channels = normalize_channels(in_ch);

                    int swr_ok = 1;
                    if (actx->sample_rate > 0 && actx->sample_fmt != AV_SAMPLE_FMT_NONE) {
                        swr_ok = (ensure_audio_swr(r, actx->sample_rate, actx->sample_fmt, &actx->ch_layout) == 0);
                    }
                    if (swr_ok) {
                        r->audio_stream_idx = aidx;
                        r->audio_dec_ctx = actx;
                    } else {
                        r->out_sample_rate = 0;
                        r->out_channels = 0;
                        avcodec_free_context(&actx);
                    }
                } else {
                    avcodec_free_context(&actx);
                }
            }
        }
    }

    r->pkt = av_packet_alloc();
    r->video_frame = av_frame_alloc();
    r->audio_frame = av_frame_alloc();
    if (!r->pkt || !r->video_frame || !r->audio_frame) {
        set_err(err_buf, err_buf_len, "failed to allocate packet/frames", 0);
        av_reader_close(r);
        return NULL;
    }

    if (r->fmt_ctx->start_time != AV_NOPTS_VALUE && !is_rtsp_url(url)) {
        r->base_pts_us = r->fmt_ctx->start_time; // AV_TIME_BASE is microseconds
        r->has_base_pts = 1;
    }

    return r;
}

void av_reader_abort(av_reader_t *r) {
    if (!r) return;
    __atomic_store_n(&r->abort_flag, 1, __ATOMIC_SEQ_CST);
}

void av_reader_close(av_reader_t *r) {
    if (!r) return;
    if (r->pkt) av_packet_free(&r->pkt);
    if (r->video_frame) av_frame_free(&r->video_frame);
    if (r->audio_frame) av_frame_free(&r->audio_frame);
    if (r->sws_ctx) sws_freeContext(r->sws_ctx);
    if (r->bgr_buf) av_free(r->bgr_buf);
    if (r->swr_ctx) swr_free(&r->swr_ctx);
    av_channel_layout_uninit(&r->swr_in_layout);
    if (r->pcm_buf) av_free(r->pcm_buf);
    if (r->video_dec_ctx) avcodec_free_context(&r->video_dec_ctx);
    if (r->audio_dec_ctx) avcodec_free_context(&r->audio_dec_ctx);
    if (r->fmt_ctx) avformat_close_input(&r->fmt_ctx);
    free(r);
}

int av_reader_has_audio(const av_reader_t *r) {
    return (r != NULL && r->audio_stream_idx >= 0 && r->audio_dec_ctx != NULL &&
            r->out_sample_rate > 0 && r->out_channels > 0) ? 1 : 0;
}

int av_reader_audio_sample_rate(const av_reader_t *r) {
    return r ? r->out_sample_rate : 0;
}

int av_reader_audio_channels(const av_reader_t *r) {
    return r ? r->out_channels : 0;
}

int av_reader_video_width(const av_reader_t *r) {
    return (r && r->video_dec_ctx) ? r->video_dec_ctx->width : 0;
}

int av_reader_video_height(const av_reader_t *r) {
    return (r && r->video_dec_ctx) ? r->video_dec_ctx->height : 0;
}

static int convert_video_frame_to_event(av_reader_t *r, av_reader_event_t *ev) {
    AVFrame *f = r->video_frame;
    int w = f->width;
    int h = f->height;
    enum AVPixelFormat src_fmt = (enum AVPixelFormat)f->format;
    if (w <= 0 || h <= 0 || src_fmt == AV_PIX_FMT_NONE) {
        return -1;
    }

    if (!r->sws_ctx || r->sws_width != w || r->sws_height != h || r->sws_src_fmt != src_fmt) {
        if (r->sws_ctx) {
            sws_freeContext(r->sws_ctx);
            r->sws_ctx = NULL;
        }
        r->sws_ctx = sws_getContext(w, h, src_fmt,
                                    w, h, AV_PIX_FMT_BGR24,
                                    SWS_BILINEAR, NULL, NULL, NULL);
        if (!r->sws_ctx) {
            return -1;
        }
        int needed = av_image_get_buffer_size(AV_PIX_FMT_BGR24, w, h, 1);
        if (needed <= 0) return -1;
        if (needed > r->bgr_buf_size) {
            if (r->bgr_buf) av_free(r->bgr_buf);
            r->bgr_buf = (uint8_t *)av_malloc((size_t)needed);
            if (!r->bgr_buf) {
                r->bgr_buf_size = 0;
                return -1;
            }
            r->bgr_buf_size = needed;
        }
        r->sws_width = w;
        r->sws_height = h;
        r->sws_src_fmt = src_fmt;
    }

    uint8_t *dst_data[4] = { r->bgr_buf, NULL, NULL, NULL };
    int dst_linesize[4] = { w * 3, 0, 0, 0 };
    sws_scale(r->sws_ctx, (const uint8_t *const *)f->data, f->linesize, 0, h, dst_data, dst_linesize);

    int64_t pts_raw = f->best_effort_timestamp;
    if (pts_raw == AV_NOPTS_VALUE) {
        pts_raw = f->pts;
    }
    int64_t pts_us = 0;
    if (pts_raw != AV_NOPTS_VALUE) {
        int64_t abs_us = stream_pts_to_us(r->fmt_ctx->streams[r->video_stream_idx], pts_raw);
        anchor_base_pts(r, abs_us);
        pts_us = abs_us - r->base_pts_us;
        if (pts_us < 0) pts_us = 0;
    } else if (r->has_video_pts) {
        pts_us = r->last_video_pts_us + 33333;
    }
    r->last_video_pts_us = pts_us;
    r->has_video_pts = 1;

    ev->type = AV_READER_EVENT_VIDEO;
    ev->data = r->bgr_buf;
    ev->data_size = w * h * 3;
    ev->width = w;
    ev->height = h;
    ev->sample_rate = 0;
    ev->channels = 0;
    ev->pts_us = pts_us;
    ev->duration_us = 0;
    return 0;
}

static int convert_audio_frame_to_event(av_reader_t *r, av_reader_event_t *ev) {
    AVFrame *f = r->audio_frame;
    if (f->nb_samples <= 0) {
        return -1;
    }

    int in_rate = f->sample_rate > 0 ? f->sample_rate
                : (r->audio_dec_ctx->sample_rate > 0 ? r->audio_dec_ctx->sample_rate : r->out_sample_rate);
    enum AVSampleFormat in_fmt = (f->format != AV_SAMPLE_FMT_NONE)
                               ? (enum AVSampleFormat)f->format
                               : r->audio_dec_ctx->sample_fmt;
    const AVChannelLayout *in_layout = (f->ch_layout.nb_channels > 0)
                                     ? &f->ch_layout
                                     : &r->audio_dec_ctx->ch_layout;
    if (ensure_audio_swr(r, in_rate, in_fmt, in_layout) < 0) {
        return -1;
    }

    int64_t delay = swr_get_delay(r->swr_ctx, in_rate);
    int max_out = (int)av_rescale_rnd(delay + f->nb_samples, r->out_sample_rate, in_rate, AV_ROUND_UP);
    if (max_out <= 0) max_out = f->nb_samples + 64;

    int needed = max_out * r->out_channels * 2;
    if (needed > r->pcm_buf_cap) {
        if (r->pcm_buf) av_free(r->pcm_buf);
        r->pcm_buf = (uint8_t *)av_malloc((size_t)needed);
        if (!r->pcm_buf) {
            r->pcm_buf_cap = 0;
            return -1;
        }
        r->pcm_buf_cap = needed;
    }

    uint8_t *out_planes[1] = { r->pcm_buf };
    int out_samples = swr_convert(r->swr_ctx, out_planes, max_out,
                                  (const uint8_t **)f->extended_data, f->nb_samples);
    if (out_samples <= 0) {
        return -1;
    }

    int64_t pts_raw = f->best_effort_timestamp;
    if (pts_raw == AV_NOPTS_VALUE) {
        pts_raw = f->pts;
    }

    int64_t raw_pts_us = -1;
    if (pts_raw != AV_NOPTS_VALUE && r->has_base_pts) {
        int64_t abs_us = stream_pts_to_us(r->fmt_ctx->streams[r->audio_stream_idx], pts_raw);
        raw_pts_us = abs_us - r->base_pts_us;

        // Guard against RTSP cameras whose initial audio RTP clock differs from video before RTCP SR
        if (!r->audio_offset_checked && r->has_video_pts) {
            r->audio_offset_checked = 1;
            int64_t diff = raw_pts_us - r->last_video_pts_us;
            if (diff > 2000000LL || diff < -2000000LL) {
                r->audio_pts_offset_us = -diff;
            }
        }
        raw_pts_us += r->audio_pts_offset_us;
        if (raw_pts_us < 0) raw_pts_us = 0;
    }

    // Drive audio PTS from a continuous sample-accurate clock with gentle PLL slew
    // so RTP burst jitter and swr delay do not cause overlapping/gapped chunks,
    // while 24/7 crystal clock drift stays locked to stream timestamps.
    int64_t pts_us = 0;
    int64_t slew_us = 0;
    if (!r->has_audio_pts) {
        if (raw_pts_us >= 0) {
            pts_us = raw_pts_us;
        } else if (r->has_video_pts) {
            pts_us = r->last_video_pts_us;
        }
        r->audio_timeline_base_us = pts_us;
        r->audio_timeline_samples = 0;
    } else {
        int64_t expected_us = r->audio_timeline_base_us +
                              (r->audio_timeline_samples * 1000000LL) / r->out_sample_rate;
        if (expected_us < r->last_audio_pts_us) {
            expected_us = r->last_audio_pts_us;
        }
        pts_us = expected_us;
        if (raw_pts_us >= 0) {
            int64_t drift = raw_pts_us - expected_us;
            if (drift > 500000LL) {
                // Only re-anchor forward on a genuine dropout (where video also advanced),
                // not on a spurious RTCP SR audio-only jump ahead of video.
                if (r->has_video_pts && raw_pts_us > r->last_video_pts_us + 1000000LL) {
                    r->audio_pts_offset_us -= drift;
                } else {
                    r->audio_timeline_base_us = raw_pts_us;
                    r->audio_timeline_samples = 0;
                    pts_us = raw_pts_us;
                }
            } else if (drift < -500000LL) {
                // Discontinuous backward jump (e.g. RTCP SR re-sync): never move PTS backward.
                r->audio_pts_offset_us -= drift;
            } else if (drift > 20000LL || drift < -20000LL) {
                // Gentle PLL slew (1/32 of drift, capped to +-2000us per chunk) to track
                // long-running crystal offset without audible jitter or backward PTS.
                slew_us = drift / 32;
                if (slew_us > 2000LL) slew_us = 2000LL;
                if (slew_us < -2000LL) slew_us = -2000LL;
            }
        }
    }

    int64_t nom_dur_us = ((int64_t)out_samples * 1000000LL) / r->out_sample_rate;
    if (slew_us < -(nom_dur_us / 4)) {
        slew_us = -(nom_dur_us / 4);
    }
    r->audio_timeline_base_us += slew_us;
    r->audio_timeline_samples += out_samples;
    int64_t next_pts_us = r->audio_timeline_base_us +
                          (r->audio_timeline_samples * 1000000LL) / r->out_sample_rate;
    if (next_pts_us <= pts_us) {
        next_pts_us = pts_us + (nom_dur_us > 0 ? nom_dur_us : 1);
    }
    int64_t dur_us = next_pts_us - pts_us;
    r->last_audio_pts_us = next_pts_us;
    r->has_audio_pts = 1;

    ev->type = AV_READER_EVENT_AUDIO;
    ev->data = r->pcm_buf;
    ev->data_size = out_samples * r->out_channels * 2;
    ev->width = 0;
    ev->height = 0;
    ev->sample_rate = r->out_sample_rate;
    ev->channels = r->out_channels;
    ev->pts_us = pts_us;
    ev->duration_us = dur_us;
    return 0;
}

int av_reader_read_event(av_reader_t *r, av_reader_event_t *out_event) {
    if (!r || !out_event) return AV_READER_EVENT_ERROR;
    memset(out_event, 0, sizeof(*out_event));

    for (;;) {
        if (__atomic_load_n(&r->abort_flag, __ATOMIC_SEQ_CST) != 0) {
            out_event->type = AV_READER_EVENT_EOF;
            return AV_READER_EVENT_EOF;
        }

        // 1. Drain any pending decoded audio frames first
        if (r->pending_audio_drain && r->audio_dec_ctx) {
            av_frame_unref(r->audio_frame);
            int ret = avcodec_receive_frame(r->audio_dec_ctx, r->audio_frame);
            if (ret == 0) {
                if (convert_audio_frame_to_event(r, out_event) == 0) {
                    return AV_READER_EVENT_AUDIO;
                }
                continue;
            }
            r->pending_audio_drain = 0;
        }

        // 2. Drain any pending decoded video frames
        if (r->pending_video_drain && r->video_dec_ctx) {
            av_frame_unref(r->video_frame);
            int ret = avcodec_receive_frame(r->video_dec_ctx, r->video_frame);
            if (ret == 0) {
                if (convert_video_frame_to_event(r, out_event) == 0) {
                    return AV_READER_EVENT_VIDEO;
                }
                continue;
            }
            r->pending_video_drain = 0;
        }

        // 3. If EOF was reached, flush remaining buffered frames from decoders
        if (r->eof_reached) {
            if (!r->flushed_video && r->video_dec_ctx) {
                r->flushed_video = 1;
                if (avcodec_send_packet(r->video_dec_ctx, NULL) >= 0) {
                    r->pending_video_drain = 1;
                    continue;
                }
            }
            if (!r->flushed_audio && r->audio_dec_ctx) {
                r->flushed_audio = 1;
                if (avcodec_send_packet(r->audio_dec_ctx, NULL) >= 0) {
                    r->pending_audio_drain = 1;
                    continue;
                }
            }
            out_event->type = AV_READER_EVENT_EOF;
            return AV_READER_EVENT_EOF;
        }

        // 4. Read next demuxed packet unless we are retrying a previously EAGAIN'd packet
        if (!r->has_pending_pkt) {
            set_deadline(r, r->timeout_us);
            int ret = av_read_frame(r->fmt_ctx, r->pkt);
            set_deadline(r, 0);

            if (ret == AVERROR_EOF) {
                r->eof_reached = 1;
                continue;
            }
            if (ret < 0) {
                if (ret == AVERROR(EAGAIN)) {
                    continue;
                }
                out_event->type = AV_READER_EVENT_ERROR;
                return AV_READER_EVENT_ERROR;
            }
        }

        if (r->pkt->stream_index == r->video_stream_idx) {
            int sret = avcodec_send_packet(r->video_dec_ctx, r->pkt);
            if (sret == AVERROR(EAGAIN)) {
                r->has_pending_pkt = 1;
                r->pending_video_drain = 1;
            } else {
                r->has_pending_pkt = 0;
                av_packet_unref(r->pkt);
                if (sret >= 0) {
                    r->pending_video_drain = 1;
                }
            }
        } else if (r->audio_stream_idx >= 0 && r->pkt->stream_index == r->audio_stream_idx && r->audio_dec_ctx) {
            int sret = avcodec_send_packet(r->audio_dec_ctx, r->pkt);
            if (sret == AVERROR(EAGAIN)) {
                r->has_pending_pkt = 1;
                r->pending_audio_drain = 1;
            } else {
                r->has_pending_pkt = 0;
                av_packet_unref(r->pkt);
                if (sret >= 0) {
                    r->pending_audio_drain = 1;
                }
            }
        } else {
            r->has_pending_pkt = 0;
            av_packet_unref(r->pkt);
        }
    }
}
