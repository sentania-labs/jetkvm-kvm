#ifndef JETKVM_POWER_HOLD_H
#define JETKVM_POWER_HOLD_H

#include <stdbool.h>
#include <stdint.h>

// The hold that confirms "Power off" or "Power on" on the display. It has no
// display code, so that it can be tested on the build machine.

typedef struct {
    // armed: a press is under way that can still send its command.
    bool armed;
    // power_on: the button read "Hold to power on" when the press began.
    bool power_on;
    uint32_t start_ms;
} power_hold_t;

typedef enum {
    POWER_HOLD_PRESSED,
    POWER_HOLD_PRESSING,
    // The finger left the button, or a swipe took the press.
    POWER_HOLD_ENDED,
} power_hold_event_t;

typedef enum {
    POWER_HOLD_NOTHING,
    // Show the seconds that remain.
    POWER_HOLD_COUNT,
    // Send the command that power_on names. It comes once for a press.
    POWER_HOLD_SEND,
    // The hold is given up: show the text from before it.
    POWER_HOLD_RESET,
} power_hold_result_t;

// power_on is what the button reads now, and page_up says if its page is the
// one on the display. A hold is only good for the text and the page that it
// began with.
power_hold_result_t power_hold_step(power_hold_t *hold, power_hold_event_t event, bool power_on, bool page_up,
                                    uint32_t now_ms, uint32_t hold_ms, int *seconds);

#endif
