#include "av_writer.h"
#include "av_compat.h"

#include <ctype.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

struct av_writer_t {
    AVFormatContext *fmt_ctx;
    int header_written;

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

static const AVCodec *pick_video_encoder(const char *fourcc) {
    char lower[16] = {0};
    if (fourcc) {
        for (int i = 0; i < 15 && fourcc[i] != '\0'; i++) {
            lower[i] = (char)tolower((unsigned char)fourcc[i]);
        }
    }

    const AVCodec *c = NULL;
    if (strcmp(lower, "avc1") == 0 || strcmp(lower, "avc3") == 0 ||
        strcmp(lower, "h264") == 0 || strcmp(lower, "x264") == 0) {
        c = find_sw_encoder_by_name("libx264");
        if (!c) c = find_sw_encoder_by_name("libopenh264");
        if (!c) c = avcodec_find_encoder(AV_CODEC_ID_MPEG4);
    } else if (strcmp(lower, "hev1") == 0 || strcmp(lower, "hvc1") == 0 ||
               strcmp(lower, "hevc") == 0 || strcmp(lower, "h265") == 0) {
        c = find_sw_encoder_by_name("libx265");
        if (!c) c = find_sw_encoder_by_name("libx264");
        if (!c) c = avcodec_find_encoder(AV_CODEC_ID_MPEG4);
    } else if (strcmp(lower, "mjpg") == 0 || strcmp(lower, "mjpeg") == 0) {
        c = find_sw_encoder_by_name("mjpeg");
        if (!c) c = avcodec_find_encoder(AV_CODEC_ID_MJPEG);
    } else if (strcmp(lower, "mp4v") == 0 || strcmp(lower, "xvid") == 0 || lower[0] == '\0') {
        c = avcodec_find_encoder(AV_CODEC_ID_MPEG4);
    } else {
        // Unknown FourCC: let VideoWriter fall back cleanly to OpenCV/gocv.
        return NULL;
    }
    return c;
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

av_writer_t *av_writer_open(const char *filename,
                            const char *codec_fourcc,
                            int width,
                            int height,
                            int fps,
                            int audio_sample_rate,
                            int audio_channels,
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

    // --- Video stream ---
    const AVCodec *venc = pick_video_encoder(codec_fourcc);
    if (!venc) {
        set_w_err(err_buf, err_buf_len, "no suitable video encoder found", 0);
        free_writer(w);
        return NULL;
    }

    w->video_stream = avformat_new_stream(w->fmt_ctx, NULL);
    if (!w->video_stream) {
        set_w_err(err_buf, err_buf_len, "avformat_new_stream video failed", 0);
        free_writer(w);
        return NULL;
    }
    w->video_enc_ctx = avcodec_alloc_context3(venc);
    if (!w->video_enc_ctx) {
        set_w_err(err_buf, err_buf_len, "video encoder alloc failed", 0);
        free_writer(w);
        return NULL;
    }

    w->video_enc_ctx->width = w->out_width;
    w->video_enc_ctx->height = w->out_height;
    w->video_enc_ctx->pix_fmt = (venc->id == AV_CODEC_ID_MJPEG) ? AV_PIX_FMT_YUVJ420P : AV_PIX_FMT_YUV420P;
    // Use 1/1000 for MPEG-4/MJPEG (MPEG-4 max spec denominator is 65535); 1/90000 otherwise.
    w->video_enc_ctx->time_base = (venc->id == AV_CODEC_ID_MPEG4 || venc->id == AV_CODEC_ID_MJPEG)
        ? (AVRational){1, 1000}
        : (AVRational){1, 90000};
    w->video_enc_ctx->framerate = (AVRational){fps, 1};
    w->video_enc_ctx->gop_size = fps * 2 > 0 ? fps * 2 : 10;
    w->video_enc_ctx->max_b_frames = 0; // simpler low-latency PTS ordering for VFR

    int is_x264 = (venc->id == AV_CODEC_ID_H264 && venc->name && strcmp(venc->name, "libx264") == 0);
    if (!is_x264) {
        int64_t target_br = (int64_t)w->out_width * (int64_t)w->out_height * 2LL;
        if (target_br < 500000) target_br = 500000;
        if (target_br > 8000000) target_br = 8000000;
        w->video_enc_ctx->bit_rate = target_br;
    }

    if (w->fmt_ctx->oformat->flags & AVFMT_GLOBALHEADER) {
        w->video_enc_ctx->flags |= AV_CODEC_FLAG_GLOBAL_HEADER;
    }

    AVDictionary *vopts = NULL;
    if (is_x264) {
        av_dict_set(&vopts, "preset", "veryfast", 0);
        av_dict_set(&vopts, "crf", "23", 0);
    }

    ret = avcodec_open2(w->video_enc_ctx, venc, &vopts);
    av_dict_free(&vopts);
    if (ret < 0) {
        char prefix[128];
        snprintf(prefix, sizeof(prefix), "video avcodec_open2 (%s) failed", venc->name ? venc->name : "unknown");
        set_w_err(err_buf, err_buf_len, prefix, ret);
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

    // --- Optional Audio stream (AAC when supported by container) ---
    int aac_supported = avformat_query_codec(w->fmt_ctx->oformat, AV_CODEC_ID_AAC, FF_COMPLIANCE_NORMAL);
    if (audio_sample_rate > 0 && audio_channels > 0 && aac_supported != 0) {
        const AVCodec *aenc = avcodec_find_encoder(AV_CODEC_ID_AAC);
        if (aenc) {
            w->audio_stream = avformat_new_stream(w->fmt_ctx, NULL);
            w->audio_enc_ctx = avcodec_alloc_context3(aenc);
            if (!w->audio_stream || !w->audio_enc_ctx) {
                set_w_err(err_buf, err_buf_len, "audio stream/encoder alloc failed", 0);
                free_writer(w);
                return NULL;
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

            ret = avcodec_open2(w->audio_enc_ctx, aenc, NULL);
            if (ret < 0) {
                set_w_err(err_buf, err_buf_len, "audio avcodec_open2 failed", ret);
                free_writer(w);
                return NULL;
            }

            ret = avcodec_parameters_from_context(w->audio_stream->codecpar, w->audio_enc_ctx);
            if (ret < 0) {
                set_w_err(err_buf, err_buf_len, "audio avcodec_parameters_from_context failed", ret);
                free_writer(w);
                return NULL;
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
                free_writer(w);
                return NULL;
            }

            int frame_sz = w->audio_enc_ctx->frame_size > 0 ? w->audio_enc_ctx->frame_size : 1024;
            w->audio_fifo = av_audio_fifo_alloc(w->audio_enc_ctx->sample_fmt, ch, frame_sz * 4);
            w->audio_frame = av_frame_alloc();
            if (!w->audio_fifo || !w->audio_frame) {
                set_w_err(err_buf, err_buf_len, "audio fifo/frame alloc failed", 0);
                free_writer(w);
                return NULL;
            }
            w->audio_frame->nb_samples = frame_sz;
            w->audio_frame->format = w->audio_enc_ctx->sample_fmt;
            av_channel_layout_copy(&w->audio_frame->ch_layout, &w->audio_enc_ctx->ch_layout);
            w->audio_frame->sample_rate = enc_rate;
            ret = av_frame_get_buffer(w->audio_frame, 0);
            if (ret < 0) {
                set_w_err(err_buf, err_buf_len, "audio av_frame_get_buffer failed", ret);
                free_writer(w);
                return NULL;
            }

            w->has_audio = 1;
            w->in_sample_rate = audio_sample_rate;
            w->in_channels = ch;
            w->enc_sample_rate = enc_rate;
            w->enc_channels = ch;
        }
    }

    w->pkt = av_packet_alloc();
    if (!w->pkt) {
        set_w_err(err_buf, err_buf_len, "packet alloc failed", 0);
        free_writer(w);
        return NULL;
    }

    if (!(w->fmt_ctx->oformat->flags & AVFMT_NOFILE)) {
        ret = avio_open(&w->fmt_ctx->pb, filename, AVIO_FLAG_WRITE);
        if (ret < 0) {
            set_w_err(err_buf, err_buf_len, "avio_open failed", ret);
            free_writer(w);
            return NULL;
        }
    }

    AVDictionary *mux_opts = NULL;
    if (is_mp4_like(filename)) {
        av_dict_set(&mux_opts, "movflags", "+faststart", 0);
    }
    ret = avformat_write_header(w->fmt_ctx, &mux_opts);
    av_dict_free(&mux_opts);
    if (ret < 0) {
        set_w_err(err_buf, err_buf_len, "avformat_write_header failed", ret);
        free_writer(w);
        return NULL;
    }
    w->header_written = 1;

    return w;
}

int av_writer_write_video(av_writer_t *w,
                          const uint8_t *bgr_data,
                          int width,
                          int height,
                          int stride,
                          int64_t pts_us) {
    if (!w || !bgr_data || width <= 0 || height <= 0 || stride <= 0) {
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
        // Flush video
        if (w->video_enc_ctx) {
            if (avcodec_send_frame(w->video_enc_ctx, NULL) >= 0) {
                drain_encoder_packets(w, w->video_enc_ctx, w->video_stream);
            }
        }
        ret = av_write_trailer(w->fmt_ctx);
    }

    free_writer(w);
    return ret;
}
