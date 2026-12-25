#include "power_hold.h"

power_hold_result_t power_hold_step(power_hold_t *hold, power_hold_event_t event, bool power_on, bool page_up,
                                    uint32_t now_ms, uint32_t hold_ms, int *seconds) {
    if (event == POWER_HOLD_PRESSED) {
        hold->armed = page_up;
        hold->power_on = power_on;
        hold->start_ms = now_ms;
        return POWER_HOLD_NOTHING;
    }
    if (!hold->armed) {
        return POWER_HOLD_NOTHING;
    }
    if (event == POWER_HOLD_ENDED || !page_up || power_on != hold->power_on) {
        hold->armed = false;
        return POWER_HOLD_RESET;
    }

    uint32_t held = now_ms - hold->start_ms;
    if (held >= hold_ms) {
        hold->armed = false;
        return POWER_HOLD_SEND;
    }
    // As on the reboot page: whole seconds, and never less than one.
    int remaining = (int)((hold_ms - held) / 1000);
    *seconds = remaining < 1 ? 1 : remaining;
    return POWER_HOLD_COUNT;
}
