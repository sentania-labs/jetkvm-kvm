#define _POSIX_C_SOURCE 200809L
#include <pthread.h>
#include <stdatomic.h>
#include <string.h>
#include <time.h>
#include "console_still.h"

// At most this many samples in each direction go into one pixel of the still.
#define CONSOLE_STILL_TAPS 3
#define CONSOLE_STILL_HD_HEIGHT 720
#define CONSOLE_STILL_FILL_PERCENT 2

static uint8_t clamp_u8(int value)
{
    return value < 0 ? 0 : value > 255 ? 255 : (uint8_t)value;
}

void console_still_sample(const uint8_t *yuyv, uint32_t stride, uint32_t width, uint32_t height, uint16_t *out)
{
    memset(out, 0, CONSOLE_STILL_PIXELS * sizeof(uint16_t));
    if (yuyv == NULL || width < 2 || height < 1 || stride < width * 2)
        return;

    uint32_t out_w = CONSOLE_STILL_WIDTH, out_h = CONSOLE_STILL_HEIGHT;
    if ((uint64_t)width * CONSOLE_STILL_HEIGHT > (uint64_t)height * CONSOLE_STILL_WIDTH)
        out_h = (uint32_t)((uint64_t)height * CONSOLE_STILL_WIDTH / width);
    else
        out_w = (uint32_t)((uint64_t)width * CONSOLE_STILL_HEIGHT / height);
    // The page is not exactly 16:9. A frame that misses an edge by less
    // than CONSOLE_STILL_FILL_PERCENT of the page is stretched to it.
    if (CONSOLE_STILL_WIDTH - out_w <= CONSOLE_STILL_WIDTH * CONSOLE_STILL_FILL_PERCENT / 100)
        out_w = CONSOLE_STILL_WIDTH;
    if (CONSOLE_STILL_HEIGHT - out_h <= CONSOLE_STILL_HEIGHT * CONSOLE_STILL_FILL_PERCENT / 100)
        out_h = CONSOLE_STILL_HEIGHT;
    if (out_w < 1)
        out_w = 1;
    if (out_h < 1)
        out_h = 1;
    uint32_t left = (CONSOLE_STILL_WIDTH - out_w) / 2, top = (CONSOLE_STILL_HEIGHT - out_h) / 2;

    // BT.709 for HD, BT.601 below, as the encoder signals it.
    bool hd = height >= CONSOLE_STILL_HD_HEIGHT;
    int rv = hd ? 459 : 409, gu = hd ? 55 : 100, gv = hd ? 136 : 208, bu = hd ? 541 : 516;

    for (uint32_t oy = 0; oy < out_h; oy++)
    {
        uint32_t y0 = (uint32_t)((uint64_t)oy * height / out_h);
        uint32_t y1 = (uint32_t)((uint64_t)(oy + 1) * height / out_h);
        uint32_t rows = y1 > y0 ? y1 - y0 : 1;
        uint32_t taps_y = rows < CONSOLE_STILL_TAPS ? rows : CONSOLE_STILL_TAPS;
        uint16_t *line = out + (size_t)(top + oy) * CONSOLE_STILL_WIDTH + left;

        for (uint32_t ox = 0; ox < out_w; ox++)
        {
            uint32_t x0 = (uint32_t)((uint64_t)ox * width / out_w);
            uint32_t x1 = (uint32_t)((uint64_t)(ox + 1) * width / out_w);
            uint32_t cols = x1 > x0 ? x1 - x0 : 1;
            uint32_t taps_x = cols < CONSOLE_STILL_TAPS ? cols : CONSOLE_STILL_TAPS;

            uint32_t sum_y = 0, sum_u = 0, sum_v = 0;
            for (uint32_t ty = 0; ty < taps_y; ty++)
            {
                uint32_t sy = y0 + (2 * ty + 1) * rows / (2 * taps_y);
                if (sy >= height)
                    sy = height - 1;
                const uint8_t *row = yuyv + (size_t)sy * stride;
                for (uint32_t tx = 0; tx < taps_x; tx++)
                {
                    uint32_t sx = x0 + (2 * tx + 1) * cols / (2 * taps_x);
                    if (sx >= width)
                        sx = width - 1;
                    // The last pixel of an odd width has no pair of its own.
                    uint32_t pair = sx / 2;
                    if (pair * 2 + 1 >= width)
                        pair = (width - 2) / 2;
                    sum_y += row[(size_t)sx * 2];
                    sum_u += row[(size_t)pair * 4 + 1];
                    sum_v += row[(size_t)pair * 4 + 3];
                }
            }
            int taps = (int)(taps_x * taps_y);
            int c = 298 * ((int)sum_y / taps - 16) + 128;
            int u = (int)sum_u / taps - 128, v = (int)sum_v / taps - 128;
            uint8_t r = clamp_u8((c + rv * v) >> 8);
            uint8_t g = clamp_u8((c - gu * u - gv * v) >> 8);
            uint8_t b = clamp_u8((c + bu * u) >> 8);
            line[ox] = (uint16_t)(((r >> 3) << 11) | ((g >> 2) << 5) | (b >> 3));
        }
    }
}

static pthread_mutex_t still_take_mutex = PTHREAD_MUTEX_INITIALIZER;
static pthread_mutex_t still_mutex = PTHREAD_MUTEX_INITIALIZER;
static pthread_cond_t still_cond;
static pthread_once_t still_once = PTHREAD_ONCE_INIT;
static atomic_bool still_wanted = false;
static bool still_done = false;
static uint16_t still_buffers[2][CONSOLE_STILL_PIXELS];
// still_buffers[still_front] is the latest still; the capture thread samples
// into the other one.
static int still_front = 0;
static uint32_t still_generation = 0;
static uint32_t still_fetched = 0;
static uint32_t still_width = 0;
static uint32_t still_height = 0;

static void still_init(void)
{
    pthread_condattr_t attr;
    pthread_condattr_init(&attr);
    pthread_condattr_setclock(&attr, CLOCK_MONOTONIC);
    pthread_cond_init(&still_cond, &attr);
    pthread_condattr_destroy(&attr);
}

bool console_still_wanted(void)
{
    return atomic_load(&still_wanted);
}

void console_still_offer(const uint8_t *yuyv, uint32_t stride, uint32_t width, uint32_t height)
{
    pthread_once(&still_once, still_init);
    if (!atomic_load(&still_wanted))
        return;

    // Only this thread writes still_front, and only with the lock held, so
    // the back buffer is free for the sampling without the lock.
    int back = 1 - still_front;
    console_still_sample(yuyv, stride, width, height, still_buffers[back]);

    pthread_mutex_lock(&still_mutex);
    // A caller that gave up meanwhile was told that there is no frame.
    if (atomic_load(&still_wanted))
    {
        still_front = back;
        still_generation++;
        still_width = width;
        still_height = height;
        still_done = true;
        atomic_store(&still_wanted, false);
        pthread_cond_signal(&still_cond);
    }
    pthread_mutex_unlock(&still_mutex);
}

int console_still_take(int timeout_ms, uint32_t *source_width, uint32_t *source_height)
{
    pthread_once(&still_once, still_init);
    if (timeout_ms < 0)
        timeout_ms = 0;

    struct timespec deadline;
    clock_gettime(CLOCK_MONOTONIC, &deadline);
    deadline.tv_sec += timeout_ms / 1000;
    deadline.tv_nsec += (long)(timeout_ms % 1000) * 1000000L;
    if (deadline.tv_nsec >= 1000000000L)
    {
        deadline.tv_sec++;
        deadline.tv_nsec -= 1000000000L;
    }

    pthread_mutex_lock(&still_take_mutex);
    pthread_mutex_lock(&still_mutex);
    still_done = false;
    atomic_store(&still_wanted, true);
    int rc = 0;
    while (!still_done && rc == 0)
    {
        rc = pthread_cond_timedwait(&still_cond, &still_mutex, &deadline);
    }
    atomic_store(&still_wanted, false);
    int status = still_done ? CONSOLE_STILL_OK : CONSOLE_STILL_NO_FRAME;
    if (still_done)
    {
        if (source_width != NULL)
            *source_width = still_width;
        if (source_height != NULL)
            *source_height = still_height;
    }
    pthread_mutex_unlock(&still_mutex);
    pthread_mutex_unlock(&still_take_mutex);
    return status;
}

bool console_still_fetch(uint16_t *pixels)
{
    pthread_mutex_lock(&still_mutex);
    bool fresh = still_generation != still_fetched;
    if (fresh)
    {
        memcpy(pixels, still_buffers[still_front], sizeof(still_buffers[0]));
        still_fetched = still_generation;
    }
    pthread_mutex_unlock(&still_mutex);
    return fresh;
}
