#ifndef JETKVM_POWER_HOLD_H
#define JETKVM_POWER_HOLD_H

#include <stdbool.h>
#include <stdint.h>

// The hold that confirms "Power off" or "Power on" on the display. It has no
// display code, so that it can be tested on the build machine.
//
// The hold cuts the power of a computer: in doubt it is given up. It is good
// only for one unbroken press that began on the button, stayed inside it, and
// under which nothing changed. A hold that was given up sends nothing until a
// new press begins, which takes a lift of the finger first.

#define POWER_HOLD_SECONDS 5
#define POWER_HOLD_MS (POWER_HOLD_SECONDS * 1000)
// Two samples farther apart than this leave a time in which the finger was
// not watched.
#define POWER_HOLD_MAX_GAP_MS 500

#define POWER_HOLD_STRING(value) #value
#define POWER_HOLD_EXPANDED(value) POWER_HOLD_STRING(value)
#define POWER_HOLD_HINT "Press and hold for\n" POWER_HOLD_EXPANDED(POWER_HOLD_SECONDS) " seconds"

typedef struct {
    // armed: a press is under way that can still send its command.
    bool armed;
    // power_on: the button read "Hold to power on" when the press began.
    bool power_on;
    uint32_t start_ms;
    uint32_t last_ms;
    // contacts: the count of the touch reader when the press began.
    uint32_t contacts;
} power_hold_t;

// What the display shows and reads at one event of the button.
typedef struct {
    bool power_on;
    // inside: the finger is within the bounds of the button.
    bool inside;
    // usable: the page is up, lit and has no message.
    bool usable;
    // contacts: the count of lifts and new contacts of the touch reader.
    uint32_t contacts;
    uint32_t now_ms;
} power_hold_sample_t;

typedef enum {
    POWER_HOLD_PRESSED,
    POWER_HOLD_PRESSING,
    // The finger left the button, or a swipe took the press.
    POWER_HOLD_ENDED,
} power_hold_event_t;

typedef enum {
    POWER_HOLD_NOTHING,
    // A hold began, for the command that power_on names.
    POWER_HOLD_BEGUN,
    // Show the seconds that remain.
    POWER_HOLD_COUNT,
    // Send the command that power_on names. It comes once for a press.
    POWER_HOLD_SEND,
    // The hold is given up: show the text from before it.
    POWER_HOLD_RESET,
} power_hold_result_t;

power_hold_result_t power_hold_step(power_hold_t *hold, power_hold_event_t event, const power_hold_sample_t *sample,
                                    int *seconds);

// power_hold_cancel gives the hold up. It says if there was one.
bool power_hold_cancel(power_hold_t *hold);

#endif
