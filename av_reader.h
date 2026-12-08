#ifndef GO_VIDEOSOURCE_AV_READER_H
#define GO_VIDEOSOURCE_AV_READER_H

#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

#define AV_READER_EVENT_VIDEO        1
#define AV_READER_EVENT_AUDIO        2
#define AV_READER_EVENT_EOF          3
#define AV_READER_EVENT_ERROR        4
#define AV_READER_EVENT_VIDEO_PACKET 5

typedef struct av_reader_t av_reader_t;

typedef struct av_reader_event_t {
    int type;
    const uint8_t *data;
    int data_size;
    int width;
    int height;
    int sample_rate;
    int channels;
    int64_t pts_us;
    int64_t dts_us;
    int64_t duration_us;
    int is_keyframe;
} av_reader_event_t;

typedef struct av_reader_video_params_t {
    int codec_id;
    char codec_name[32];
    int width;
    int height;
    int pix_fmt;
    int profile;
    int level;
    int64_t bit_rate;
    int time_base_num;
    int time_base_den;
    int fps_num;
    int fps_den;
    const uint8_t *extradata;
    int extradata_size;
} av_reader_video_params_t;

av_reader_t *av_reader_open(const char *url,
                            const char *options_str,
                            int timeout_ms,
                            int enable_audio,
                            char *err_buf,
                            int err_buf_len);

av_reader_t *av_reader_open_ex(const char *url,
                               const char *options_str,
                               int timeout_ms,
                               int enable_audio,
                               int emit_video_packets,
                               int max_decode_fps,
                               char *err_buf,
                               int err_buf_len);

void av_reader_abort(av_reader_t *r);
void av_reader_close(av_reader_t *r);

int av_reader_has_audio(const av_reader_t *r);
int av_reader_audio_sample_rate(const av_reader_t *r);
int av_reader_audio_channels(const av_reader_t *r);
int av_reader_video_width(const av_reader_t *r);
int av_reader_video_height(const av_reader_t *r);
int av_reader_get_video_params(const av_reader_t *r, av_reader_video_params_t *out);

int av_reader_read_event(av_reader_t *r, av_reader_event_t *out_event);

#ifdef __cplusplus
}
#endif

#endif // GO_VIDEOSOURCE_AV_READER_H
