// The power page of the built-in display on the build machine: the screen code
// of the native library, with a display in memory and the touch reader of LVGL
// fed through a pipe. "harness <pipe> <case>" does one thing to the page and
// prints what the page sent to the app.
#include <assert.h>
#include <fcntl.h>
#include <linux/input.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include <lvgl.h>

#include "power_hold.h"
#include "screen.h"
#include "ui/actions.h"
#include "ui/screens.h"
#include "ui/ui.h"

static const char *pipe_path;
static int pipe_fd;
static uint32_t now_ms;
static uint8_t draw[300 * 240 * 2];
static int rotation = 270;

static uint32_t tick(void) { return now_ms; }
static void flush(lv_display_t *d, const lv_area_t *a, uint8_t *pixels) {
    (void)a;
    (void)pixels;
    lv_display_flush_ready(d);
}

// screen.c is built to call these in the place of the framebuffer and of the
// search for touch devices.
lv_display_t *harness_display_create(void) {
    lv_display_t *d = lv_display_create(240, 300);
    lv_display_set_buffers(d, draw, NULL, sizeof(draw), LV_DISPLAY_RENDER_MODE_PARTIAL);
    lv_display_set_flush_cb(d, flush);
    lv_tick_set_cb(tick);
    return d;
}
void harness_set_file(lv_display_t *d, const char *path) {
    (void)d;
    (void)path;
}
lv_result_t harness_discovery_start(lv_evdev_discovery_cb_t cb, void *user_data) {
    lv_indev_t *indev = lv_evdev_create(LV_INDEV_TYPE_POINTER, pipe_path);
    assert(indev != NULL);
    cb(indev, LV_EVDEV_TYPE_ABS, user_data);
    return LV_RESULT_OK;
}

void jetkvm_call_rpc_handler(const char *method, const char *params) {
    (void)params;
    printf("%s@%u\n", method, (unsigned)now_ms);
}

static void run(uint32_t ms) {
    for (uint32_t i = 0; i < ms; i += 10) {
        now_ms += 10;
        lvgl_tick();
    }
}

static void emit(int type, int code, int value) {
    struct input_event event = {.type = type, .code = code, .value = value};
    assert(write(pipe_fd, &event, sizeof(event)) == sizeof(event));
}
static void report(void) { emit(EV_SYN, SYN_REPORT, 0); }

// place reports the finger at a point of the screen, as the touch panel does.
static void place(int x, int y) {
    int raw_x = rotation == 90 ? y : 239 - y;
    int raw_y = rotation == 90 ? 299 - x - 20 : x;
    emit(EV_ABS, ABS_MT_POSITION_X, raw_x);
    emit(EV_ABS, ABS_MT_POSITION_Y, raw_y);
}
static void move(int x, int y) {
    place(x, y);
    report();
}
static void press(int x, int y) {
    emit(EV_ABS, ABS_MT_TRACKING_ID, 1);
    place(x, y);
    emit(EV_KEY, BTN_TOUCH, 1);
    report();
}
static void lift(void) {
    emit(EV_ABS, ABS_MT_TRACKING_ID, -1);
    emit(EV_KEY, BTN_TOUCH, 0);
    report();
}

static lv_area_t button;
static int middle_x(void) { return (button.x1 + button.x2) / 2; }
static int middle_y(void) { return (button.y1 + button.y2) / 2; }
static void find_button(void) {
    lv_obj_update_layout(objects.power_screen);
    lv_obj_get_coords(objects.power_button, &button);
}
static void press_button(void) {
    find_button();
    press(middle_x(), middle_y());
}

static void show_message(void) {
    lvgl_label_set_text(objects.power_message, "Power off failed");
    lv_obj_add_flag(objects.power_label, LV_OBJ_FLAG_HIDDEN);
    lv_obj_clear_flag(objects.power_message, LV_OBJ_FLAG_HIDDEN);
}

int main(int argc, char **argv) {
    assert(argc == 3);
    setvbuf(stdout, NULL, _IONBF, 0);
    pipe_path = argv[1];
    const char *what = argv[2];
    // Open for reading too: the reader's open does not wait then.
    pipe_fd = open(pipe_path, O_RDWR);
    assert(pipe_fd >= 0);

    bool at_90 = strcmp(what, "full-90") == 0;
    if (at_90) {
        rotation = 90;
    }
    lvgl_init(rotation);
    lv_obj_clear_flag(objects.menu_btn_advanced_power, LV_OBJ_FLAG_HIDDEN);
    action_switch_to_power(NULL);
    run(200);
    find_button();

    if (strcmp(what, "full") == 0 || at_90) {
        printf("press@%u\n", (unsigned)now_ms);
        press_button();
        run(POWER_HOLD_MS + 4000);
        lift();
    } else if (strcmp(what, "tap") == 0) {
        press_button();
        run(150);
        lift();
    } else if (strcmp(what, "slide-off") == 0) {
        press(middle_x(), button.y1 + 2);
        run(100);
        for (int y = button.y1 + 1; y >= button.y1 - 8; y--) {
            move(middle_x(), y);
            run(40);
        }
    } else if (strcmp(what, "slide-off-and-back") == 0) {
        press_button();
        run(1000);
        move(middle_x(), button.y1 - 4);
        run(100);
        move(middle_x(), middle_y());
    } else if (strcmp(what, "swipe") == 0) {
        press_button();
        run(1000);
        for (int i = 1; i <= 8; i++) {
            move(middle_x() + 15 * i, middle_y());
            run(40);
        }
    } else if (strcmp(what, "lift-and-press-in-one-read") == 0) {
        press_button();
        run(4600);
        lift();
        press_button();
        run(6000);
        // The next press, after a lift that is read, holds again.
        lift();
        run(100);
        press_button();
    } else if (strcmp(what, "new-contact-in-one-read") == 0) {
        press_button();
        run(4600);
        emit(EV_ABS, ABS_MT_TRACKING_ID, -1);
        emit(EV_ABS, ABS_MT_TRACKING_ID, 0);
        report();
    } else if (strcmp(what, "second-finger") == 0) {
        press_button();
        run(1000);
        emit(EV_ABS, ABS_MT_SLOT, 1);
        emit(EV_ABS, ABS_MT_TRACKING_ID, 2);
        report();
    } else if (strcmp(what, "events-lost") == 0) {
        press_button();
        run(1000);
        emit(EV_SYN, SYN_DROPPED, 0);
        report();
    } else if (strcmp(what, "rotate-180") == 0 || strcmp(what, "rotate-90") == 0) {
        press_button();
        run(1000);
        lvgl_set_rotation(NULL, strcmp(what, "rotate-90") == 0 ? 90 : 180);
    } else if (strcmp(what, "page-away-and-back") == 0) {
        press_button();
        run(1000);
        lv_screen_load(objects.console_screen);
        lv_screen_load(objects.power_screen);
    } else if (strcmp(what, "text-away-and-back") == 0) {
        press_button();
        run(1000);
        lvgl_label_set_text(objects.power_button_label, "Hold to power on");
        lvgl_label_set_text(objects.power_button_label, "Hold to power off");
    } else if (strcmp(what, "dim-and-lit") == 0) {
        press_button();
        run(1000);
        lvgl_obj_add_state(objects.power_button, LV_STATE_USER_2);
        lv_obj_remove_state(objects.power_button, LV_STATE_USER_2);
    } else if (strcmp(what, "press-while-dim") == 0) {
        lvgl_obj_add_state(objects.power_button, LV_STATE_USER_2);
        press_button();
        run(100);
        lv_obj_remove_state(objects.power_button, LV_STATE_USER_2);
    } else if (strcmp(what, "tap-during-message") == 0) {
        show_message();
        run(100);
        press_button();
        run(150);
        lift();
        run(150);
        bool stays = !lv_obj_has_flag(objects.power_message, LV_OBJ_FLAG_HIDDEN)
            && lv_obj_has_flag(objects.power_label, LV_OBJ_FLAG_HIDDEN)
            && strcmp(lv_label_get_text(objects.power_message), "Power off failed") == 0;
        printf("message %s\n", stays ? "stays" : "gone");
        press_button();
    } else if (strcmp(what, "prompt") == 0) {
        printf("%s\n", strcmp(lv_label_get_text(objects.power_label), POWER_HOLD_HINT) == 0 ? "prompt ok" : "prompt wrong");
    } else {
        fprintf(stderr, "no case %s\n", what);
        return 2;
    }
    run(POWER_HOLD_MS + 2000);
    return 0;
}
