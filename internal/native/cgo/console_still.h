#ifndef CONSOLE_STILL_H
#define CONSOLE_STILL_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

// The still picture of the connected computer's screen on the console page
// of the built-in display: one captured frame, sampled down to the size of
// the page's image in RGB565.
#define CONSOLE_STILL_WIDTH 300
#define CONSOLE_STILL_HEIGHT 168
#define CONSOLE_STILL_PIXELS (CONSOLE_STILL_WIDTH * CONSOLE_STILL_HEIGHT)

#define CONSOLE_STILL_OK 0
#define CONSOLE_STILL_NO_FRAME -1

/**
 * @brief Sample a YUYV frame down to CONSOLE_STILL_WIDTH x CONSOLE_STILL_HEIGHT RGB565
 *
 * The picture keeps its shape: a frame that is not close to 16:9 gets black
 * bars.
 *
 * @param yuyv The frame, limited-range YUYV
 * @param size The bytes of the frame that hold picture data
 * @param stride The bytes from one row of the frame to the next
 * @param width The width of the frame in pixels
 * @param height The height of the frame in pixels
 * @param out CONSOLE_STILL_PIXELS pixels
 * @return false, and a black still, when height rows of width pixels do not fit in size
 */
bool console_still_sample(const uint8_t *yuyv, size_t size, uint32_t stride, uint32_t width, uint32_t height, uint16_t *out);

/**
 * @brief Tell if a still is waited for; the capture thread asks this for each frame
 */
bool console_still_wanted(void);

/**
 * @brief Give the waiting caller a still of this frame; called by the capture thread
 *
 * The caller that waited when the sampling began gets the still. A frame
 * that does not fit in size gives no still.
 */
void console_still_offer(const uint8_t *yuyv, size_t size, uint32_t stride, uint32_t width, uint32_t height);

/**
 * @brief Wait for a still of the next captured frame
 *
 * The still is of a frame that the capture thread began to sample after
 * this call began. It is not on the display: console_still_copy gives its
 * pixels.
 *
 * @param timeout_ms How long to wait for a frame
 * @param id The number of the still, never 0
 * @param source_width The width of the captured frame
 * @param source_height The height of the captured frame
 * @return int CONSOLE_STILL_OK, or CONSOLE_STILL_NO_FRAME when no frame came in time
 */
int console_still_take(int timeout_ms, uint32_t *id, uint32_t *source_width, uint32_t *source_height);

/**
 * @brief Copy the still with this number, if it is the latest one
 *
 * @param id The number that console_still_take gave
 * @param pixels CONSOLE_STILL_PIXELS pixels
 * @return true if pixels holds the still
 */
bool console_still_copy(uint32_t id, uint16_t *pixels);

#endif // CONSOLE_STILL_H
