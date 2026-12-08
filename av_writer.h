#ifndef GO_VIDEOSOURCE_AV_WRITER_H
#define GO_VIDEOSOURCE_AV_WRITER_H

#include <stdint.h>
#include "av_reader.h"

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

av_writer_t *av_writer_open_ex(const char *filename,
                               const char *codec_fourcc,
                               int width,
                               int height,
                               int fps,
                               int audio_sample_rate,
                               int audio_channels,
                               int allow_hw_encode,
                               char *err_buf,
                               int err_buf_len);

av_writer_t *av_writer_open_passthrough(const char *filename,
                                        const av_reader_video_params_t *video_params,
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

int av_writer_write_video_packet(av_writer_t *w,
                                 const uint8_t *data,
                                 int size,
                                 int64_t pts_us,
                                 int64_t dts_us,
                                 int64_t duration_us,
                                 int is_keyframe);

int av_writer_write_audio(av_writer_t *w,
                          const uint8_t *pcm_s16_data,
                          int pcm_bytes,
                          int64_t pts_us);

int av_writer_has_audio(const av_writer_t *w);
const char *av_writer_video_encoder_name(const av_writer_t *w);

int av_writer_close(av_writer_t *w);

// Sets an atomic abort flag passed to av_transcode_portable_ex.
void av_transcode_set_abort(volatile int *abort_flag);

// Transcodes src_filename into dst_filename scaled to max target_width (keeping aspect ratio),
// stream-copying the audio track when compatible with the output container.
int av_transcode_portable(const char *src_filename,
                          const char *dst_filename,
                          const char *codec_fourcc,
                          int target_width,
                          int allow_hw_encode,
                          char *err_buf,
                          int err_buf_len);

// Same as av_transcode_portable, with an optional atomic abort_flag polled during transcoding.
int av_transcode_portable_ex(const char *src_filename,
                             const char *dst_filename,
                             const char *codec_fourcc,
                             int target_width,
                             int allow_hw_encode,
                             const volatile int *abort_flag,
                             char *err_buf,
                             int err_buf_len);

#ifdef __cplusplus
}
#endif

#endif // GO_VIDEOSOURCE_AV_WRITER_H
