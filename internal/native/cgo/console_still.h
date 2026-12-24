#ifndef CONSOLE_STILL_H
#define CONSOLE_STILL_H

#include <stdbool.h>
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
 * @param stride The bytes from one row of the frame to the next
 * @param width The width of the frame in pixels
 * @param height The height of the frame in pixels
 * @param out CONSOLE_STILL_PIXELS pixels
 */
void console_still_sample(const uint8_t *yuyv, uint32_t stride, uint32_t width, uint32_t height, uint16_t *out);

/**
 * @brief Tell if a still is waited for; the capture thread asks this for each frame
 */
bool console_still_wanted(void);

/**
 * @brief Give the waiting caller a still of this frame; called by the capture thread
 */
void console_still_offer(const uint8_t *yuyv, uint32_t stride, uint32_t width, uint32_t height);

/**
 * @brief Wait for a still of the next captured frame
 *
 * @param timeout_ms How long to wait for a frame
 * @param source_width The width of the captured frame
 * @param source_height The height of the captured frame
 * @return int CONSOLE_STILL_OK, or CONSOLE_STILL_NO_FRAME when no frame came in time
 */
int console_still_take(int timeout_ms, uint32_t *source_width, uint32_t *source_height);

/**
 * @brief Copy the latest still when it is newer than the one fetched before; called by the UI thread
 *
 * @param pixels CONSOLE_STILL_PIXELS pixels
 * @return true if pixels holds a new still
 */
bool console_still_fetch(uint16_t *pixels);

#endif // CONSOLE_STILL_H
