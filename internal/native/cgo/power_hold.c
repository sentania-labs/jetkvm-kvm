#include "power_hold.h"

power_hold_result_t power_hold_step(power_hold_t *hold, power_hold_event_t event, const power_hold_sample_t *sample,
                                    int *seconds) {
    if (event == POWER_HOLD_PRESSED) {
        hold->armed = sample->usable && sample->inside;
        hold->power_on = sample->power_on;
        hold->start_ms = sample->now_ms;
        hold->last_ms = sample->now_ms;
        hold->contacts = sample->contacts;
        return hold->armed ? POWER_HOLD_BEGUN : POWER_HOLD_NOTHING;
    }
    if (!hold->armed) {
        return POWER_HOLD_NOTHING;
    }
    if (event == POWER_HOLD_ENDED || !sample->usable || !sample->inside || sample->power_on != hold->power_on ||
        sample->contacts != hold->contacts || sample->now_ms - hold->last_ms > POWER_HOLD_MAX_GAP_MS) {
        hold->armed = false;
        return POWER_HOLD_RESET;
    }
    hold->last_ms = sample->now_ms;

    uint32_t held = sample->now_ms - hold->start_ms;
    if (held >= POWER_HOLD_MS) {
        hold->armed = false;
        return POWER_HOLD_SEND;
    }
    // As on the reboot page: whole seconds, and never less than one.
    int remaining = (int)((POWER_HOLD_MS - held) / 1000);
    *seconds = remaining < 1 ? 1 : remaining;
    return POWER_HOLD_COUNT;
}

bool power_hold_cancel(power_hold_t *hold) {
    bool armed = hold->armed;
    hold->armed = false;
    return armed;
}
