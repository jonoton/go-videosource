#include "av_writer.h"
#include "av_compat.h"

#include <ctype.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

struct av_writer_t {
    AVFormatContext *fmt_ctx;
    int header_written;
    int passthrough;

    // Video
    AVStream *video_stream;
    AVCodecContext *video_enc_ctx;
    struct SwsContext *sws_ctx;
    int sws_in_w;
    int sws_in_h;
    AVFrame *video_frame;
    AVPacket *pkt;
    int out_width;
    int out_height;
    int fps;
    int64_t last_video_pts;
    int has_video_pts;
    int64_t last_video_dts;
    int has_video_dts;
    char video_encoder_name[64];

    // Audio (optional)
    int has_audio;
    AVStream *audio_stream;
    AVCodecContext *audio_enc_ctx;
    struct SwrContext *swr_ctx;
    AVAudioFifo *audio_fifo;
    AVFrame *audio_frame;
    int in_sample_rate;
    int in_channels;
    int enc_sample_rate;
    int enc_channels;
    int64_t audio_next_pts; // in encoder samples
    int has_audio_written;
};

static void set_w_err(char *err_buf, int err_buf_len, const char *prefix, int av_err) {
    if (!err_buf || err_buf_len <= 0) return;
    if (av_err < 0) {
        char av_msg[128];
        av_strerror(av_err, av_msg, sizeof(av_msg));
        snprintf(err_buf, (size_t)err_buf_len, "%s: %s", prefix, av_msg);
    } else {
        snprintf(err_buf, (size_t)err_buf_len, "%s", prefix);
    }
}

static const AVCodec *find_sw_encoder_by_name(const char *name) {
    const AVCodec *c = avcodec_find_encoder_by_name(name);
    if (c && (c->capabilities & AV_CODEC_CAP_HARDWARE)) {
        return NULL;
    }
    return c;
}

static void add_candidate(const AVCodec **list, int *count, int max_out, const AVCodec *c) {
    if (!c || *count >= max_out) return;
    for (int i = 0; i < *count; i++) {
        if (list[i] == c) return;
    }
    list[(*count)++] = c;
}

static int pick_video_encoders(const char *fourcc, int allow_hw, const AVCodec **out, int max_out) {
    char lower[16] = {0};
    if (fourcc) {
        for (int i = 0; i < 15 && fourcc[i] != '\0'; i++) {
            lower[i] = (char)tolower((unsigned char)fourcc[i]);
        }
    }

    int count = 0;
    if (strcmp(lower, "avc1") == 0 || strcmp(lower, "avc3") == 0 ||
        strcmp(lower, "h264") == 0 || strcmp(lower, "x264") == 0) {
        if (allow_hw) {
            add_candidate(out, &count, max_out, avcodec_find_encoder_by_name("h264_nvenc"));
            add_candidate(out, &count, max_out, avcodec_find_encoder_by_name("h264_videotoolbox"));
            add_candidate(out, &count, max_out, avcodec_find_encoder_by_name("h264_qsv"));
        }
        add_candidate(out, &count, max_out, find_sw_encoder_by_name("libx264"));
        add_candidate(out, &count, max_out, find_sw_encoder_by_name("libopenh264"));
        add_candidate(out, &count, max_out, avcodec_find_encoder(AV_CODEC_ID_MPEG4));
    } else if (strcmp(lower, "hev1") == 0 || strcmp(lower, "hvc1") == 0 ||
               strcmp(lower, "hevc") == 0 || strcmp(lower, "h265") == 0) {
        if (allow_hw) {
            add_candidate(out, &count, max_out, avcodec_find_encoder_by_name("hevc_nvenc"));
            add_candidate(out, &count, max_out, avcodec_find_encoder_by_name("hevc_videotoolbox"));
            add_candidate(out, &count, max_out, avcodec_find_encoder_by_name("hevc_qsv"));
        }
        add_candidate(out, &count, max_out, find_sw_encoder_by_name("libx265"));
        add_candidate(out, &count, max_out, find_sw_encoder_by_name("libx264"));
        add_candidate(out, &count, max_out, avcodec_find_encoder(AV_CODEC_ID_MPEG4));
    } else if (strcmp(lower, "mjpg") == 0 || strcmp(lower, "mjpeg") == 0) {
        add_candidate(out, &count, max_out, find_sw_encoder_by_name("mjpeg"));
        add_candidate(out, &count, max_out, avcodec_find_encoder(AV_CODEC_ID_MJPEG));
    } else if (strcmp(lower, "mp4v") == 0 || strcmp(lower, "xvid") == 0 || lower[0] == '\0') {
        // Note: MPEG-4 Part 2 has no modern GPU encoder; keep MPEG-4 SW when explicitly requested.
        add_candidate(out, &count, max_out, avcodec_find_encoder(AV_CODEC_ID_MPEG4));
    } else {
        // Unknown FourCC: let VideoWriter fall back cleanly to OpenCV/gocv.
        return 0;
    }
    return count;
}

static AVCodecContext *open_best_video_encoder(const AVFormatContext *fmt_ctx,
                                               const char *fourcc,
                                               int width,
                                               int height,
                                               int fps,
                                               int allow_hw,
                                               char *chosen_name,
                                               int chosen_name_len,
                                               char *err_buf,
                                               int err_buf_len) {
    const AVCodec *candidates[12];
    int n_cand = pick_video_encoders(fourcc, allow_hw, candidates, 12);
    if (n_cand <= 0) {
        set_w_err(err_buf, err_buf_len, "no suitable video encoder found", 0);
        return NULL;
    }

    int last_err = 0;
    const char *last_name = "unknown";
    for (int i = 0; i < n_cand; i++) {
        const AVCodec *venc = candidates[i];
        last_name = venc->name ? venc->name : "unknown";
        AVCodecContext *ctx = avcodec_alloc_context3(venc);
        if (!ctx) {
            continue;
        }

        int is_hw = (venc->capabilities & AV_CODEC_CAP_HARDWARE) != 0 ||
                    (venc->name && (strstr(venc->name, "_nvenc") != NULL ||
                                    strstr(venc->name, "_qsv") != NULL ||
                                    strstr(venc->name, "_videotoolbox") != NULL));
        enum AVPixelFormat pref_fmt = (venc->id == AV_CODEC_ID_MJPEG) ? AV_PIX_FMT_YUVJ420P
                                    : (is_hw ? AV_PIX_FMT_NV12 : AV_PIX_FMT_YUV420P);
        enum AVPixelFormat fb_fmt = (venc->id == AV_CODEC_ID_MJPEG) ? AV_PIX_FMT_YUVJ420P : AV_PIX_FMT_YUV420P;
        enum AVPixelFormat pix_fmt = av_pick_encoder_pix_fmt(ctx, venc, pref_fmt, fb_fmt);
        if (pix_fmt == AV_PIX_FMT_NONE) {
            avcodec_free_context(&ctx);
            continue;
        }

        ctx->width = width;
        ctx->height = height;
        ctx->pix_fmt = pix_fmt;
        // Use 1/1000 for MPEG-4/MJPEG (MPEG-4 max spec denominator is 65535); 1/90000 otherwise.
        ctx->time_base = (venc->id == AV_CODEC_ID_MPEG4 || venc->id == AV_CODEC_ID_MJPEG)
            ? (AVRational){1, 1000}
            : (AVRational){1, 90000};
        ctx->framerate = (AVRational){fps, 1};
        ctx->gop_size = fps * 2 > 0 ? fps * 2 : 10;
        ctx->max_b_frames = 0; // simpler low-latency PTS ordering for VFR

        int is_x264 = (venc->id == AV_CODEC_ID_H264 && venc->name && strcmp(venc->name, "libx264") == 0);
        int is_x265 = (venc->id == AV_CODEC_ID_HEVC && venc->name && strcmp(venc->name, "libx265") == 0);
        int is_nvenc = (venc->name && strstr(venc->name, "_nvenc") != NULL);

        if (!is_x264 && !is_x265) {
            int64_t target_br = (int64_t)width * (int64_t)height * 2LL;
            if (target_br < 500000) target_br = 500000;
            if (target_br > 8000000) target_br = 8000000;
            ctx->bit_rate = target_br;
        }

        if (fmt_ctx && fmt_ctx->oformat && (fmt_ctx->oformat->flags & AVFMT_GLOBALHEADER)) {
            ctx->flags |= AV_CODEC_FLAG_GLOBAL_HEADER;
        }

        AVDictionary *vopts = NULL;
        if (is_x264) {
            av_dict_set(&vopts, "preset", "veryfast", 0);
            av_dict_set(&vopts, "crf", "23", 0);
        } else if (is_x265) {
            av_dict_set(&vopts, "preset", "veryfast", 0);
            av_dict_set(&vopts, "crf", "28", 0);
        } else if (is_nvenc) {
            av_dict_set(&vopts, "preset", "p4", 0);
            av_dict_set(&vopts, "tune", "ll", 0);
        }

        int ret = avcodec_open2(ctx, venc, &vopts);
        av_dict_free(&vopts);
        if (ret == 0) {
            if (chosen_name && chosen_name_len > 0) {
                snprintf(chosen_name, (size_t)chosen_name_len, "%s", last_name);
            }
            return ctx;
        }
        last_err = ret;
        avcodec_free_context(&ctx);
    }

    char prefix[128];
    snprintf(prefix, sizeof(prefix), "video avcodec_open2 (%s) failed", last_name);
    set_w_err(err_buf, err_buf_len, prefix, last_err);
    return NULL;
}

static int drain_encoder_packets(av_writer_t *w, AVCodecContext *enc_ctx, AVStream *st) {
    for (;;) {
        av_packet_unref(w->pkt);
        int ret = avcodec_receive_packet(enc_ctx, w->pkt);
        if (ret == AVERROR(EAGAIN) || ret == AVERROR_EOF) {
            return 0;
        }
        if (ret < 0) {
            return ret;
        }
        av_packet_rescale_ts(w->pkt, enc_ctx->time_base, st->time_base);
        w->pkt->stream_index = st->index;
        ret = av_interleaved_write_frame(w->fmt_ctx, w->pkt);
        if (ret < 0) {
            return ret;
        }
    }
}

static int is_mp4_like(const char *filename) {
    if (!filename) return 0;
    const char *dot = strrchr(filename, '.');
    if (!dot) return 0;
    char ext[16] = {0};
    for (int i = 0; i < 15 && dot[i + 1] != '\0'; i++) {
        ext[i] = (char)tolower((unsigned char)dot[i + 1]);
    }
    return (strcmp(ext, "mp4") == 0 || strcmp(ext, "m4v") == 0 || strcmp(ext, "mov") == 0);
}

static void free_writer(av_writer_t *w) {
    if (!w) return;
    if (w->pkt) av_packet_free(&w->pkt);
    if (w->video_frame) av_frame_free(&w->video_frame);
    if (w->audio_frame) av_frame_free(&w->audio_frame);
    if (w->sws_ctx) sws_freeContext(w->sws_ctx);
    if (w->swr_ctx) swr_free(&w->swr_ctx);
    if (w->audio_fifo) av_audio_fifo_free(w->audio_fifo);
    if (w->video_enc_ctx) avcodec_free_context(&w->video_enc_ctx);
    if (w->audio_enc_ctx) avcodec_free_context(&w->audio_enc_ctx);
    if (w->fmt_ctx) {
        if (!(w->fmt_ctx->oformat->flags & AVFMT_NOFILE) && w->fmt_ctx->pb) {
            avio_closep(&w->fmt_ctx->pb);
        }
        avformat_free_context(w->fmt_ctx);
    }
    free(w);
}

static int setup_audio_stream(av_writer_t *w,
                              int audio_sample_rate,
                              int audio_channels,
                              char *err_buf,
                              int err_buf_len) {
    int aac_supported = avformat_query_codec(w->fmt_ctx->oformat, AV_CODEC_ID_AAC, FF_COMPLIANCE_NORMAL);
    if (audio_sample_rate <= 0 || audio_channels <= 0 || aac_supported == 0) {
        return 0;
    }

    const AVCodec *aenc = avcodec_find_encoder(AV_CODEC_ID_AAC);
    if (!aenc) {
        return 0;
    }

    w->audio_stream = avformat_new_stream(w->fmt_ctx, NULL);
    w->audio_enc_ctx = avcodec_alloc_context3(aenc);
    if (!w->audio_stream || !w->audio_enc_ctx) {
        set_w_err(err_buf, err_buf_len, "audio stream/encoder alloc failed", 0);
        return -1;
    }
    int ch = audio_channels <= 1 ? 1 : 2;
    int enc_rate = av_pick_encoder_sample_rate(w->audio_enc_ctx, aenc, audio_sample_rate);
    enum AVSampleFormat enc_fmt = av_pick_encoder_sample_fmt(w->audio_enc_ctx, aenc, AV_SAMPLE_FMT_FLTP);

    av_channel_layout_default(&w->audio_enc_ctx->ch_layout, ch);
    w->audio_enc_ctx->sample_rate = enc_rate;
    w->audio_enc_ctx->sample_fmt = enc_fmt;
    w->audio_enc_ctx->bit_rate = ch == 1 ? 64000 : 128000;
    w->audio_enc_ctx->time_base = (AVRational){1, enc_rate};

    if (w->fmt_ctx->oformat->flags & AVFMT_GLOBALHEADER) {
        w->audio_enc_ctx->flags |= AV_CODEC_FLAG_GLOBAL_HEADER;
    }

    int ret = avcodec_open2(w->audio_enc_ctx, aenc, NULL);
    if (ret < 0) {
        set_w_err(err_buf, err_buf_len, "audio avcodec_open2 failed", ret);
        return -1;
    }

    ret = avcodec_parameters_from_context(w->audio_stream->codecpar, w->audio_enc_ctx);
    if (ret < 0) {
        set_w_err(err_buf, err_buf_len, "audio avcodec_parameters_from_context failed", ret);
        return -1;
    }
    w->audio_stream->time_base = w->audio_enc_ctx->time_base;

    AVChannelLayout in_layout = {0};
    av_channel_layout_default(&in_layout, ch);
    ret = swr_alloc_set_opts2(&w->swr_ctx,
                              &w->audio_enc_ctx->ch_layout, w->audio_enc_ctx->sample_fmt, enc_rate,
                              &in_layout, AV_SAMPLE_FMT_S16, audio_sample_rate,
                              0, NULL);
    av_channel_layout_uninit(&in_layout);
    if (ret < 0 || !w->swr_ctx || swr_init(w->swr_ctx) < 0) {
        set_w_err(err_buf, err_buf_len, "audio swr_init failed", ret);
        return -1;
    }

    int frame_sz = w->audio_enc_ctx->frame_size > 0 ? w->audio_enc_ctx->frame_size : 1024;
    w->audio_fifo = av_audio_fifo_alloc(w->audio_enc_ctx->sample_fmt, ch, frame_sz * 4);
    w->audio_frame = av_frame_alloc();
    if (!w->audio_fifo || !w->audio_frame) {
        set_w_err(err_buf, err_buf_len, "audio fifo/frame alloc failed", 0);
        return -1;
    }
    w->audio_frame->nb_samples = frame_sz;
    w->audio_frame->format = w->audio_enc_ctx->sample_fmt;
    av_channel_layout_copy(&w->audio_frame->ch_layout, &w->audio_enc_ctx->ch_layout);
    w->audio_frame->sample_rate = enc_rate;
    ret = av_frame_get_buffer(w->audio_frame, 0);
    if (ret < 0) {
        set_w_err(err_buf, err_buf_len, "audio av_frame_get_buffer failed", ret);
        return -1;
    }

    w->has_audio = 1;
    w->in_sample_rate = audio_sample_rate;
    w->in_channels = ch;
    w->enc_sample_rate = enc_rate;
    w->enc_channels = ch;
    return 0;
}

static int finalize_open_output(av_writer_t *w, const char *filename, char *err_buf, int err_buf_len) {
    w->pkt = av_packet_alloc();
    if (!w->pkt) {
        set_w_err(err_buf, err_buf_len, "packet alloc failed", 0);
        return -1;
    }

    if (!(w->fmt_ctx->oformat->flags & AVFMT_NOFILE)) {
        int ret = avio_open(&w->fmt_ctx->pb, filename, AVIO_FLAG_WRITE);
        if (ret < 0) {
            set_w_err(err_buf, err_buf_len, "avio_open failed", ret);
            return -1;
        }
    }

    AVDictionary *mux_opts = NULL;
    if (is_mp4_like(filename)) {
        av_dict_set(&mux_opts, "movflags", "+faststart", 0);
    }
    int ret = avformat_write_header(w->fmt_ctx, &mux_opts);
    av_dict_free(&mux_opts);
    if (ret < 0) {
        set_w_err(err_buf, err_buf_len, "avformat_write_header failed", ret);
        return -1;
    }
    w->header_written = 1;
    return 0;
}

av_writer_t *av_writer_open(const char *filename,
                            const char *codec_fourcc,
                            int width,
                            int height,
                            int fps,
                            int audio_sample_rate,
                            int audio_channels,
                            char *err_buf,
                            int err_buf_len) {
    return av_writer_open_ex(filename, codec_fourcc, width, height, fps,
                             audio_sample_rate, audio_channels, 0, err_buf, err_buf_len);
}

av_writer_t *av_writer_open_ex(const char *filename,
                               const char *codec_fourcc,
                               int width,
                               int height,
                               int fps,
                               int audio_sample_rate,
                               int audio_channels,
                               int allow_hw_encode,
                               char *err_buf,
                               int err_buf_len) {
    if (!filename || filename[0] == '\0' || width < 2 || height < 2) {
        set_w_err(err_buf, err_buf_len, "invalid writer parameters", 0);
        return NULL;
    }
    if (fps <= 0) fps = 10;

    av_writer_t *w = (av_writer_t *)calloc(1, sizeof(av_writer_t));
    if (!w) {
        set_w_err(err_buf, err_buf_len, "out of memory", 0);
        return NULL;
    }

    w->out_width = width & ~1;
    w->out_height = height & ~1;
    if (w->out_width < 2) w->out_width = 2;
    if (w->out_height < 2) w->out_height = 2;
    w->fps = fps;

    int ret = avformat_alloc_output_context2(&w->fmt_ctx, NULL, NULL, filename);
    if (ret < 0 || !w->fmt_ctx) {
        set_w_err(err_buf, err_buf_len, "avformat_alloc_output_context2 failed", ret);
        free_writer(w);
        return NULL;
    }

    w->video_stream = avformat_new_stream(w->fmt_ctx, NULL);
    if (!w->video_stream) {
        set_w_err(err_buf, err_buf_len, "avformat_new_stream video failed", 0);
        free_writer(w);
        return NULL;
    }

    w->video_enc_ctx = open_best_video_encoder(w->fmt_ctx, codec_fourcc, w->out_width, w->out_height,
                                               fps, allow_hw_encode,
                                               w->video_encoder_name, (int)sizeof(w->video_encoder_name),
                                               err_buf, err_buf_len);
    if (!w->video_enc_ctx) {
        free_writer(w);
        return NULL;
    }

    ret = avcodec_parameters_from_context(w->video_stream->codecpar, w->video_enc_ctx);
    if (ret < 0) {
        set_w_err(err_buf, err_buf_len, "video avcodec_parameters_from_context failed", ret);
        free_writer(w);
        return NULL;
    }
    w->video_stream->time_base = w->video_enc_ctx->time_base;
    w->video_stream->avg_frame_rate = (AVRational){fps, 1};

    w->video_frame = av_frame_alloc();
    if (!w->video_frame) {
        set_w_err(err_buf, err_buf_len, "video frame alloc failed", 0);
        free_writer(w);
        return NULL;
    }
    w->video_frame->format = w->video_enc_ctx->pix_fmt;
    w->video_frame->width = w->out_width;
    w->video_frame->height = w->out_height;
    ret = av_frame_get_buffer(w->video_frame, 0);
    if (ret < 0) {
        set_w_err(err_buf, err_buf_len, "video av_frame_get_buffer failed", ret);
        free_writer(w);
        return NULL;
    }

    if (setup_audio_stream(w, audio_sample_rate, audio_channels, err_buf, err_buf_len) < 0) {
        free_writer(w);
        return NULL;
    }

    if (finalize_open_output(w, filename, err_buf, err_buf_len) < 0) {
        free_writer(w);
        return NULL;
    }

    return w;
}

av_writer_t *av_writer_open_passthrough(const char *filename,
                                        const av_reader_video_params_t *video_params,
                                        int audio_sample_rate,
                                        int audio_channels,
                                        char *err_buf,
                                        int err_buf_len) {
    if (!filename || filename[0] == '\0' || !video_params ||
        video_params->codec_id <= 0 || video_params->width < 2 || video_params->height < 2) {
        set_w_err(err_buf, err_buf_len, "invalid passthrough writer parameters", 0);
        return NULL;
    }

    av_writer_t *w = (av_writer_t *)calloc(1, sizeof(av_writer_t));
    if (!w) {
        set_w_err(err_buf, err_buf_len, "out of memory", 0);
        return NULL;
    }
    w->passthrough = 1;
    w->out_width = video_params->width;
    w->out_height = video_params->height;
    if (video_params->fps_num > 0 && video_params->fps_den > 0) {
        w->fps = (video_params->fps_num + video_params->fps_den / 2) / video_params->fps_den;
    }
    if (w->fps <= 0) w->fps = 30;
    snprintf(w->video_encoder_name, sizeof(w->video_encoder_name), "copy");

    int ret = avformat_alloc_output_context2(&w->fmt_ctx, NULL, NULL, filename);
    if (ret < 0 || !w->fmt_ctx) {
        set_w_err(err_buf, err_buf_len, "avformat_alloc_output_context2 failed", ret);
        free_writer(w);
        return NULL;
    }

    w->video_stream = avformat_new_stream(w->fmt_ctx, NULL);
    if (!w->video_stream) {
        set_w_err(err_buf, err_buf_len, "avformat_new_stream video failed", 0);
        free_writer(w);
        return NULL;
    }

    AVCodecParameters *cp = w->video_stream->codecpar;
    cp->codec_type = AVMEDIA_TYPE_VIDEO;
    cp->codec_id = (enum AVCodecID)video_params->codec_id;
    if (cp->codec_id == AV_CODEC_ID_HEVC && is_mp4_like(filename)) {
        cp->codec_tag = MKTAG('h', 'v', 'c', '1');
    } else {
        cp->codec_tag = 0; // let output muxer pick container-appropriate FourCC tag
    }
    cp->width = video_params->width;
    cp->height = video_params->height;
    cp->format = video_params->pix_fmt;
    cp->profile = video_params->profile;
    cp->level = video_params->level;
    cp->bit_rate = video_params->bit_rate;

    if (video_params->extradata && video_params->extradata_size > 0) {
        cp->extradata = (uint8_t *)av_mallocz((size_t)video_params->extradata_size + AV_INPUT_BUFFER_PADDING_SIZE);
        if (!cp->extradata) {
            set_w_err(err_buf, err_buf_len, "extradata alloc failed", 0);
            free_writer(w);
            return NULL;
        }
        memcpy(cp->extradata, video_params->extradata, (size_t)video_params->extradata_size);
        cp->extradata_size = video_params->extradata_size;
    }

    w->video_stream->time_base = (AVRational){1, 90000};
    if (video_params->fps_num > 0 && video_params->fps_den > 0) {
        w->video_stream->avg_frame_rate = (AVRational){video_params->fps_num, video_params->fps_den};
    } else {
        w->video_stream->avg_frame_rate = (AVRational){w->fps, 1};
    }

    if (setup_audio_stream(w, audio_sample_rate, audio_channels, err_buf, err_buf_len) < 0) {
        free_writer(w);
        return NULL;
    }

    if (finalize_open_output(w, filename, err_buf, err_buf_len) < 0) {
        free_writer(w);
        return NULL;
    }

    return w;
}

int av_writer_write_video(av_writer_t *w,
                          const uint8_t *bgr_data,
                          int width,
                          int height,
                          int stride,
                          int64_t pts_us) {
    if (!w || w->passthrough || !w->video_enc_ctx || !bgr_data || width <= 0 || height <= 0 || stride <= 0) {
        return -1;
    }

    if (!w->sws_ctx || w->sws_in_w != width || w->sws_in_h != height) {
        if (w->sws_ctx) {
            sws_freeContext(w->sws_ctx);
            w->sws_ctx = NULL;
        }
        w->sws_ctx = sws_getContext(width, height, AV_PIX_FMT_BGR24,
                                    w->out_width, w->out_height, w->video_enc_ctx->pix_fmt,
                                    SWS_BILINEAR, NULL, NULL, NULL);
        if (!w->sws_ctx) return -1;
        w->sws_in_w = width;
        w->sws_in_h = height;
    }

    int ret = av_frame_make_writable(w->video_frame);
    if (ret < 0) return ret;

    const uint8_t *src_slices[4] = { bgr_data, NULL, NULL, NULL };
    int src_strides[4] = { stride, 0, 0, 0 };
    sws_scale(w->sws_ctx, src_slices, src_strides, 0, height,
              w->video_frame->data, w->video_frame->linesize);

    int64_t pts90k = 0;
    if (pts_us > 0) {
        pts90k = av_rescale_q(pts_us, (AVRational){1, 1000000}, w->video_enc_ctx->time_base);
    }
    if (w->has_video_pts && pts90k <= w->last_video_pts) {
        pts90k = w->last_video_pts + 1;
    }
    w->last_video_pts = pts90k;
    w->has_video_pts = 1;
    w->video_frame->pts = pts90k;

    ret = avcodec_send_frame(w->video_enc_ctx, w->video_frame);
    if (ret < 0) return ret;
    return drain_encoder_packets(w, w->video_enc_ctx, w->video_stream);
}

int av_writer_write_video_packet(av_writer_t *w,
                                 const uint8_t *data,
                                 int size,
                                 int64_t pts_us,
                                 int64_t dts_us,
                                 int64_t duration_us,
                                 int is_keyframe) {
    if (!w || !w->passthrough || !w->fmt_ctx || !w->video_stream || !data || size <= 0) {
        return -1;
    }

    av_packet_unref(w->pkt);
    int ret = av_new_packet(w->pkt, size);
    if (ret < 0) return ret;
    memcpy(w->pkt->data, data, (size_t)size);

    if (dts_us < 0) dts_us = 0;
    if (pts_us < dts_us) pts_us = dts_us;

    AVRational us_tb = {1, 1000000};
    int64_t dts = av_rescale_q(dts_us, us_tb, w->video_stream->time_base);
    int64_t pts = av_rescale_q(pts_us, us_tb, w->video_stream->time_base);
    int64_t dur = duration_us > 0 ? av_rescale_q(duration_us, us_tb, w->video_stream->time_base) : 0;

    if (w->has_video_dts && dts <= w->last_video_dts) {
        int64_t shift = (w->last_video_dts + 1) - dts;
        dts += shift;
        pts += shift;
    }
    if (pts < dts) {
        pts = dts;
    }
    w->last_video_dts = dts;
    w->has_video_dts = 1;
    w->last_video_pts = pts;
    w->has_video_pts = 1;

    w->pkt->pts = pts;
    w->pkt->dts = dts;
    w->pkt->duration = dur;
    w->pkt->stream_index = w->video_stream->index;
    if (is_keyframe) {
        w->pkt->flags |= AV_PKT_FLAG_KEY;
    }

    ret = av_interleaved_write_frame(w->fmt_ctx, w->pkt);
    av_packet_unref(w->pkt);
    return ret;
}

static int push_silence_samples(av_writer_t *w, int nb_samples) {
    if (nb_samples <= 0) return 0;
    uint8_t **silence = NULL;
    int ret = av_samples_alloc_array_and_samples(&silence, NULL, w->enc_channels,
                                                 nb_samples, w->audio_enc_ctx->sample_fmt, 0);
    if (ret < 0) return ret;
    av_samples_set_silence(silence, 0, nb_samples, w->enc_channels, w->audio_enc_ctx->sample_fmt);

    ret = av_audio_fifo_realloc(w->audio_fifo, av_audio_fifo_size(w->audio_fifo) + nb_samples);
    if (ret >= 0) {
        av_audio_fifo_write(w->audio_fifo, (void **)silence, nb_samples);
    }
    if (silence) {
        av_freep(&silence[0]);
        av_freep(&silence);
    }
    return ret;
}

static int encode_available_audio_frames(av_writer_t *w, int flush_partial) {
    int frame_sz = w->audio_enc_ctx->frame_size > 0 ? w->audio_enc_ctx->frame_size : 1024;

    while (av_audio_fifo_size(w->audio_fifo) >= frame_sz ||
           (flush_partial && av_audio_fifo_size(w->audio_fifo) > 0)) {
        int cur_sz = av_audio_fifo_size(w->audio_fifo);
        int to_read = cur_sz >= frame_sz ? frame_sz : cur_sz;

        int ret = av_frame_make_writable(w->audio_frame);
        if (ret < 0) return ret;

        w->audio_frame->nb_samples = frame_sz;
        if (to_read < frame_sz) {
            av_samples_set_silence(w->audio_frame->extended_data, to_read,
                                   frame_sz - to_read, w->enc_channels,
                                   w->audio_enc_ctx->sample_fmt);
        }
        if (av_audio_fifo_read(w->audio_fifo, (void **)w->audio_frame->extended_data, to_read) < to_read) {
            return -1;
        }

        w->audio_frame->pts = w->audio_next_pts;
        w->audio_next_pts += frame_sz;

        ret = avcodec_send_frame(w->audio_enc_ctx, w->audio_frame);
        if (ret < 0) return ret;
        ret = drain_encoder_packets(w, w->audio_enc_ctx, w->audio_stream);
        if (ret < 0) return ret;
    }
    return 0;
}

int av_writer_write_audio(av_writer_t *w,
                          const uint8_t *pcm_s16_data,
                          int pcm_bytes,
                          int64_t pts_us) {
    if (!w || !w->has_audio || !pcm_s16_data || pcm_bytes <= 0) {
        return 0;
    }

    int bps = w->in_channels * 2;
    if (bps <= 0) return -1;
    int in_samples = pcm_bytes / bps;
    if (in_samples <= 0) return 0;

    // Align audio timeline to clip PTS if there is a significant initial offset or dropout gap (> 500ms)
    if (pts_us >= 0) {
        int64_t expected_samples = av_rescale_q(pts_us, (AVRational){1, 1000000}, (AVRational){1, w->enc_sample_rate});
        int64_t current_samples = w->audio_next_pts + av_audio_fifo_size(w->audio_fifo);
        int64_t gap = expected_samples - current_samples;
        int64_t threshold = (int64_t)w->enc_sample_rate * 500LL / 1000LL; // 500ms
        int64_t max_pad = (int64_t)w->enc_sample_rate * 2LL; // up to 2s silence padding
        if (!w->has_audio_written && expected_samples > 0) {
            if (expected_samples <= max_pad) {
                push_silence_samples(w, (int)expected_samples);
            } else {
                w->audio_next_pts = expected_samples;
            }
        } else if (gap > threshold) {
            if (gap <= max_pad) {
                push_silence_samples(w, (int)gap);
            } else {
                // Flush FIFO then jump PTS forward
                encode_available_audio_frames(w, 1);
                w->audio_next_pts = expected_samples;
            }
        }
    }
    w->has_audio_written = 1;

    int64_t delay = swr_get_delay(w->swr_ctx, w->in_sample_rate);
    int max_out = (int)av_rescale_rnd(delay + in_samples, w->enc_sample_rate, w->in_sample_rate, AV_ROUND_UP);
    if (max_out <= 0) max_out = in_samples + 32;

    uint8_t **converted = NULL;
    int ret = av_samples_alloc_array_and_samples(&converted, NULL, w->enc_channels,
                                                 max_out, w->audio_enc_ctx->sample_fmt, 0);
    if (ret < 0) return ret;

    const uint8_t *in_planes[1] = { pcm_s16_data };
    int out_samples = swr_convert(w->swr_ctx, converted, max_out, in_planes, in_samples);
    if (out_samples > 0) {
        ret = av_audio_fifo_realloc(w->audio_fifo, av_audio_fifo_size(w->audio_fifo) + out_samples);
        if (ret >= 0) {
            av_audio_fifo_write(w->audio_fifo, (void **)converted, out_samples);
        }
    }

    if (converted) {
        av_freep(&converted[0]);
        av_freep(&converted);
    }
    if (ret < 0) return ret;

    return encode_available_audio_frames(w, 0);
}

int av_writer_has_audio(const av_writer_t *w) {
    return (w && w->has_audio) ? 1 : 0;
}

const char *av_writer_video_encoder_name(const av_writer_t *w) {
    return (w && w->video_encoder_name[0] != '\0') ? w->video_encoder_name : "";
}

int av_writer_close(av_writer_t *w) {
    if (!w) return 0;
    int ret = 0;

    if (w->header_written) {
        // Flush audio
        if (w->has_audio && w->audio_enc_ctx) {
            encode_available_audio_frames(w, 1);
            if (avcodec_send_frame(w->audio_enc_ctx, NULL) >= 0) {
                drain_encoder_packets(w, w->audio_enc_ctx, w->audio_stream);
            }
        }
        // Flush video (only when encoding, not in passthrough mode)
        if (!w->passthrough && w->video_enc_ctx) {
            if (avcodec_send_frame(w->video_enc_ctx, NULL) >= 0) {
                drain_encoder_packets(w, w->video_enc_ctx, w->video_stream);
            }
        }
        ret = av_write_trailer(w->fmt_ctx);
    }

    free_writer(w);
    return ret;
}

void av_transcode_set_abort(volatile int *abort_flag) {
    if (abort_flag) {
        __atomic_store_n(abort_flag, 1, __ATOMIC_SEQ_CST);
    }
}

static int transcode_aborted(const volatile int *abort_flag) {
    return abort_flag && __atomic_load_n(abort_flag, __ATOMIC_SEQ_CST) != 0;
}

int av_transcode_portable(const char *src_filename,
                          const char *dst_filename,
                          const char *codec_fourcc,
                          int target_width,
                          int allow_hw_encode,
                          char *err_buf,
                          int err_buf_len) {
    return av_transcode_portable_ex(src_filename, dst_filename, codec_fourcc,
                                    target_width, allow_hw_encode, NULL, err_buf, err_buf_len);
}

int av_transcode_portable_ex(const char *src_filename,
                             const char *dst_filename,
                             const char *codec_fourcc,
                             int target_width,
                             int allow_hw_encode,
                             const volatile int *abort_flag,
                             char *err_buf,
                             int err_buf_len) {
    if (!src_filename || !dst_filename || src_filename[0] == '\0' || dst_filename[0] == '\0') {
        set_w_err(err_buf, err_buf_len, "invalid transcode paths", 0);
        return -1;
    }

    AVFormatContext *in_fmt = NULL;
    AVFormatContext *out_fmt = NULL;
    AVCodecContext *dec_ctx = NULL;
    AVCodecContext *enc_ctx = NULL;
    struct SwsContext *sws_ctx = NULL;
    AVFrame *dec_frame = NULL;
    AVFrame *enc_frame = NULL;
    AVPacket *in_pkt = NULL;
    AVPacket *out_pkt = NULL;
    int ret = 0;

    if (transcode_aborted(abort_flag)) {
        set_w_err(err_buf, err_buf_len, "transcode aborted", 0);
        return AVERROR_EXIT;
    }

    ret = avformat_open_input(&in_fmt, src_filename, NULL, NULL);
    if (ret < 0) {
        set_w_err(err_buf, err_buf_len, "transcode open input failed", ret);
        goto cleanup;
    }
    ret = avformat_find_stream_info(in_fmt, NULL);
    if (ret < 0) {
        set_w_err(err_buf, err_buf_len, "transcode find_stream_info failed", ret);
        goto cleanup;
    }

    const AVCodec *vdec = NULL;
    int in_vidx = av_find_best_stream(in_fmt, AVMEDIA_TYPE_VIDEO, -1, -1, &vdec, 0);
    if (in_vidx < 0 || !vdec) {
        set_w_err(err_buf, err_buf_len, "transcode no video stream", in_vidx);
        ret = -1;
        goto cleanup;
    }
    AVStream *in_vst = in_fmt->streams[in_vidx];

    dec_ctx = avcodec_alloc_context3(vdec);
    if (!dec_ctx) {
        set_w_err(err_buf, err_buf_len, "transcode decoder alloc failed", 0);
        ret = -1;
        goto cleanup;
    }
    ret = avcodec_parameters_to_context(dec_ctx, in_vst->codecpar);
    if (ret < 0) {
        set_w_err(err_buf, err_buf_len, "transcode decoder params failed", ret);
        goto cleanup;
    }
    dec_ctx->thread_count = 0;
    ret = avcodec_open2(dec_ctx, vdec, NULL);
    if (ret < 0) {
        set_w_err(err_buf, err_buf_len, "transcode decoder open failed", ret);
        goto cleanup;
    }

    int in_w = dec_ctx->width;
    int in_h = dec_ctx->height;
    if (in_w < 2 || in_h < 2) {
        set_w_err(err_buf, err_buf_len, "transcode invalid source dimensions", 0);
        ret = -1;
        goto cleanup;
    }
    int out_w = in_w;
    int out_h = in_h;
    if (target_width >= 2 && in_w > target_width) {
        out_w = target_width;
        out_h = (int)(((int64_t)in_h * (int64_t)target_width) / (int64_t)in_w);
    }
    out_w &= ~1;
    out_h &= ~1;
    if (out_w < 2) out_w = 2;
    if (out_h < 2) out_h = 2;

    AVRational fr = av_guess_frame_rate(in_fmt, in_vst, NULL);
    int fps = (fr.num > 0 && fr.den > 0) ? (fr.num + fr.den / 2) / fr.den : 15;
    if (fps < 1) fps = 1;
    if (fps > 60) fps = 30;

    ret = avformat_alloc_output_context2(&out_fmt, NULL, NULL, dst_filename);
    if (ret < 0 || !out_fmt) {
        set_w_err(err_buf, err_buf_len, "transcode alloc output failed", ret);
        ret = -1;
        goto cleanup;
    }

    AVStream *out_vst = avformat_new_stream(out_fmt, NULL);
    if (!out_vst) {
        set_w_err(err_buf, err_buf_len, "transcode new video stream failed", 0);
        ret = -1;
        goto cleanup;
    }

    const char *eff_codec = (codec_fourcc && codec_fourcc[0] != '\0') ? codec_fourcc : "avc1";
    enc_ctx = open_best_video_encoder(out_fmt, eff_codec, out_w, out_h, fps, allow_hw_encode,
                                      NULL, 0, err_buf, err_buf_len);
    if (!enc_ctx) {
        ret = -1;
        goto cleanup;
    }
    ret = avcodec_parameters_from_context(out_vst->codecpar, enc_ctx);
    if (ret < 0) {
        set_w_err(err_buf, err_buf_len, "transcode video codecpar failed", ret);
        goto cleanup;
    }
    out_vst->time_base = enc_ctx->time_base;
    out_vst->avg_frame_rate = (AVRational){fps, 1};

    // Optional audio stream copy (zero re-encoding)
    int in_aidx = av_find_best_stream(in_fmt, AVMEDIA_TYPE_AUDIO, -1, -1, NULL, 0);
    AVStream *in_ast = NULL;
    AVStream *out_ast = NULL;
    if (in_aidx >= 0) {
        in_ast = in_fmt->streams[in_aidx];
        if (in_ast && in_ast->codecpar &&
            avformat_query_codec(out_fmt->oformat, in_ast->codecpar->codec_id, FF_COMPLIANCE_NORMAL) != 0) {
            out_ast = avformat_new_stream(out_fmt, NULL);
            if (out_ast && avcodec_parameters_copy(out_ast->codecpar, in_ast->codecpar) >= 0) {
                out_ast->codecpar->codec_tag = 0;
                out_ast->time_base = in_ast->time_base;
            } else {
                out_ast = NULL;
            }
        }
    }

    if (!(out_fmt->oformat->flags & AVFMT_NOFILE)) {
        ret = avio_open(&out_fmt->pb, dst_filename, AVIO_FLAG_WRITE);
        if (ret < 0) {
            set_w_err(err_buf, err_buf_len, "transcode avio_open failed", ret);
            goto cleanup;
        }
    }

    AVDictionary *mux_opts = NULL;
    if (is_mp4_like(dst_filename)) {
        av_dict_set(&mux_opts, "movflags", "+faststart", 0);
    }
    ret = avformat_write_header(out_fmt, &mux_opts);
    av_dict_free(&mux_opts);
    if (ret < 0) {
        set_w_err(err_buf, err_buf_len, "transcode write_header failed", ret);
        goto cleanup;
    }

    dec_frame = av_frame_alloc();
    enc_frame = av_frame_alloc();
    in_pkt = av_packet_alloc();
    out_pkt = av_packet_alloc();
    if (!dec_frame || !enc_frame || !in_pkt || !out_pkt) {
        set_w_err(err_buf, err_buf_len, "transcode frame/pkt alloc failed", 0);
        ret = -1;
        goto cleanup;
    }
    enc_frame->format = enc_ctx->pix_fmt;
    enc_frame->width = out_w;
    enc_frame->height = out_h;
    ret = av_frame_get_buffer(enc_frame, 0);
    if (ret < 0) {
        set_w_err(err_buf, err_buf_len, "transcode enc_frame buffer failed", ret);
        goto cleanup;
    }

    int sws_w = 0, sws_h = 0;
    enum AVPixelFormat sws_fmt = AV_PIX_FMT_NONE;
    int has_last_vpts = 0;
    int64_t last_vpts = 0;
    int has_last_adts = 0;
    int64_t last_adts = 0;

    for (;;) {
        if (transcode_aborted(abort_flag)) {
            ret = AVERROR_EXIT;
            set_w_err(err_buf, err_buf_len, "transcode aborted", 0);
            goto cleanup;
        }
        int rret = av_read_frame(in_fmt, in_pkt);
        if (rret == AVERROR_EOF) {
            break;
        }
        if (rret < 0) {
            ret = rret;
            set_w_err(err_buf, err_buf_len, "transcode read_frame failed", ret);
            goto cleanup;
        }

        if (in_pkt->stream_index == in_vidx) {
            int sent = 0;
            while (!sent) {
                if (transcode_aborted(abort_flag)) {
                    av_packet_unref(in_pkt);
                    ret = AVERROR_EXIT;
                    set_w_err(err_buf, err_buf_len, "transcode aborted", 0);
                    goto cleanup;
                }
                int sret = avcodec_send_packet(dec_ctx, in_pkt);
                if (sret == 0) {
                    sent = 1;
                    av_packet_unref(in_pkt);
                } else if (sret != AVERROR(EAGAIN)) {
                    av_packet_unref(in_pkt);
                    break;
                }
                int drained = 0;
                for (;;) {
                    if (transcode_aborted(abort_flag)) {
                        if (!sent) av_packet_unref(in_pkt);
                        ret = AVERROR_EXIT;
                        set_w_err(err_buf, err_buf_len, "transcode aborted", 0);
                        goto cleanup;
                    }
                    int fret = avcodec_receive_frame(dec_ctx, dec_frame);
                    if (fret == AVERROR(EAGAIN) || fret == AVERROR_EOF) {
                        break;
                    }
                    if (fret < 0) {
                        if (!sent) av_packet_unref(in_pkt);
                        ret = fret;
                        set_w_err(err_buf, err_buf_len, "transcode receive_frame failed", ret);
                        goto cleanup;
                    }
                    drained = 1;
                enum AVPixelFormat src_fmt = (enum AVPixelFormat)dec_frame->format;
                if (!sws_ctx || sws_w != dec_frame->width || sws_h != dec_frame->height || sws_fmt != src_fmt) {
                    if (sws_ctx) sws_freeContext(sws_ctx);
                    sws_ctx = sws_getContext(dec_frame->width, dec_frame->height, src_fmt,
                                             out_w, out_h, enc_ctx->pix_fmt,
                                             SWS_BILINEAR, NULL, NULL, NULL);
                    if (!sws_ctx) {
                        set_w_err(err_buf, err_buf_len, "transcode sws_getContext failed", 0);
                        ret = -1;
                        goto cleanup;
                    }
                    sws_w = dec_frame->width;
                    sws_h = dec_frame->height;
                    sws_fmt = src_fmt;
                }

                ret = av_frame_make_writable(enc_frame);
                if (ret < 0) goto cleanup;
                sws_scale(sws_ctx, (const uint8_t *const *)dec_frame->data, dec_frame->linesize,
                          0, dec_frame->height, enc_frame->data, enc_frame->linesize);

                int64_t src_pts = dec_frame->best_effort_timestamp;
                if (src_pts == AV_NOPTS_VALUE) src_pts = dec_frame->pts;
                int64_t out_pts = 0;
                if (src_pts != AV_NOPTS_VALUE) {
                    out_pts = av_rescale_q(src_pts, in_vst->time_base, enc_ctx->time_base);
                    if (out_pts < 0) out_pts = 0;
                } else if (has_last_vpts) {
                    out_pts = last_vpts + av_rescale_q(1, (AVRational){1, fps}, enc_ctx->time_base);
                }
                if (has_last_vpts && out_pts <= last_vpts) {
                    out_pts = last_vpts + 1;
                }
                last_vpts = out_pts;
                has_last_vpts = 1;
                enc_frame->pts = out_pts;

                ret = avcodec_send_frame(enc_ctx, enc_frame);
                if (ret < 0) {
                    set_w_err(err_buf, err_buf_len, "transcode send_frame failed", ret);
                    goto cleanup;
                }
                for (;;) {
                    av_packet_unref(out_pkt);
                    int pret = avcodec_receive_packet(enc_ctx, out_pkt);
                    if (pret == AVERROR(EAGAIN) || pret == AVERROR_EOF) break;
                    if (pret < 0) {
                        ret = pret;
                        goto cleanup;
                    }
                    av_packet_rescale_ts(out_pkt, enc_ctx->time_base, out_vst->time_base);
                    out_pkt->stream_index = out_vst->index;
                    ret = av_interleaved_write_frame(out_fmt, out_pkt);
                    if (ret < 0) goto cleanup;
                }
                    av_frame_unref(dec_frame);
                }
                if (!sent && !drained) {
                    av_packet_unref(in_pkt);
                    break;
                }
            }
        } else if (out_ast && in_pkt->stream_index == in_aidx) {
            av_packet_rescale_ts(in_pkt, in_ast->time_base, out_ast->time_base);
            if (in_pkt->dts == AV_NOPTS_VALUE) in_pkt->dts = in_pkt->pts;
            if (in_pkt->pts == AV_NOPTS_VALUE) in_pkt->pts = in_pkt->dts;
            if (in_pkt->dts != AV_NOPTS_VALUE) {
                if (has_last_adts && in_pkt->dts <= last_adts) {
                    int64_t shift = (last_adts + 1) - in_pkt->dts;
                    in_pkt->dts += shift;
                    if (in_pkt->pts != AV_NOPTS_VALUE) in_pkt->pts += shift;
                }
                last_adts = in_pkt->dts;
                has_last_adts = 1;
            }
            in_pkt->stream_index = out_ast->index;
            in_pkt->pos = -1;
            ret = av_interleaved_write_frame(out_fmt, in_pkt);
            av_packet_unref(in_pkt);
            if (ret < 0) goto cleanup;
        } else {
            av_packet_unref(in_pkt);
        }
    }

    // Flush decoder
    if (!transcode_aborted(abort_flag) && avcodec_send_packet(dec_ctx, NULL) >= 0) {
        for (;;) {
            if (transcode_aborted(abort_flag)) {
                ret = AVERROR_EXIT;
                set_w_err(err_buf, err_buf_len, "transcode aborted", 0);
                goto cleanup;
            }
            int fret = avcodec_receive_frame(dec_ctx, dec_frame);
            if (fret != 0) break;
            if (sws_ctx) {
                if (av_frame_make_writable(enc_frame) >= 0) {
                    sws_scale(sws_ctx, (const uint8_t *const *)dec_frame->data, dec_frame->linesize,
                              0, dec_frame->height, enc_frame->data, enc_frame->linesize);
                    int64_t src_pts = dec_frame->best_effort_timestamp;
                    int64_t out_pts = (src_pts != AV_NOPTS_VALUE)
                        ? av_rescale_q(src_pts, in_vst->time_base, enc_ctx->time_base)
                        : (has_last_vpts ? last_vpts + 1 : 0);
                    if (has_last_vpts && out_pts <= last_vpts) out_pts = last_vpts + 1;
                    last_vpts = out_pts;
                    has_last_vpts = 1;
                    enc_frame->pts = out_pts;
                    if (avcodec_send_frame(enc_ctx, enc_frame) >= 0) {
                        for (;;) {
                            av_packet_unref(out_pkt);
                            if (avcodec_receive_packet(enc_ctx, out_pkt) != 0) break;
                            av_packet_rescale_ts(out_pkt, enc_ctx->time_base, out_vst->time_base);
                            out_pkt->stream_index = out_vst->index;
                            av_interleaved_write_frame(out_fmt, out_pkt);
                        }
                    }
                }
            }
            av_frame_unref(dec_frame);
        }
    }

    // Flush encoder
    if (transcode_aborted(abort_flag)) {
        ret = AVERROR_EXIT;
        set_w_err(err_buf, err_buf_len, "transcode aborted", 0);
        goto cleanup;
    }
    if (avcodec_send_frame(enc_ctx, NULL) >= 0) {
        for (;;) {
            av_packet_unref(out_pkt);
            if (avcodec_receive_packet(enc_ctx, out_pkt) != 0) break;
            av_packet_rescale_ts(out_pkt, enc_ctx->time_base, out_vst->time_base);
            out_pkt->stream_index = out_vst->index;
            av_interleaved_write_frame(out_fmt, out_pkt);
        }
    }

    ret = av_write_trailer(out_fmt);
    if (ret < 0) {
        set_w_err(err_buf, err_buf_len, "transcode write_trailer failed", ret);
    }

cleanup:
    if (in_pkt) av_packet_free(&in_pkt);
    if (out_pkt) av_packet_free(&out_pkt);
    if (dec_frame) av_frame_free(&dec_frame);
    if (enc_frame) av_frame_free(&enc_frame);
    if (sws_ctx) sws_freeContext(sws_ctx);
    if (dec_ctx) avcodec_free_context(&dec_ctx);
    if (enc_ctx) avcodec_free_context(&enc_ctx);
    if (in_fmt) avformat_close_input(&in_fmt);
    if (out_fmt) {
        if (!(out_fmt->oformat->flags & AVFMT_NOFILE) && out_fmt->pb) {
            avio_closep(&out_fmt->pb);
        }
        avformat_free_context(out_fmt);
    }
    return ret;
}
