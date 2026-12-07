#ifndef GO_VIDEOSOURCE_AV_WRITER_H
#define GO_VIDEOSOURCE_AV_WRITER_H

#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

typedef struct av_writer_t av_writer_t;

av_writer_t *av_writer_open(const char *filename,
                            const char *codec_fourcc,
                            int width,
                            int height,
                            int fps,
                            int audio_sample_rate,
                            int audio_channels,
                            char *err_buf,
                            int err_buf_len);

int av_writer_write_video(av_writer_t *w,
                          const uint8_t *bgr_data,
                          int width,
                          int height,
                          int stride,
                          int64_t pts_us);

int av_writer_write_audio(av_writer_t *w,
                          const uint8_t *pcm_s16_data,
                          int pcm_bytes,
                          int64_t pts_us);

int av_writer_has_audio(const av_writer_t *w);

int av_writer_close(av_writer_t *w);

#ifdef __cplusplus
}
#endif

#endif // GO_VIDEOSOURCE_AV_WRITER_H
