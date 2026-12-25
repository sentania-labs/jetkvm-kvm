#ifndef SCREEN_H
#define SCREEN_H

#include <lvgl.h>

typedef void (indev_handler_t)(lv_event_code_t code);

void lvgl_set_indev_handler(indev_handler_t *handler);

void lvgl_init(u_int16_t rotation);
uint32_t lvgl_tick(void);

/**
 * @brief Put a still of the capture into the picture of the console page
 *
 * @param id The number of the still, as console_still_take gave it
 * @return true if the picture holds the still; false if a later still has replaced it
 */
bool lvgl_console_still_show(uint32_t id);
void lvgl_memory(uint32_t *free_bytes, uint32_t *total_bytes);

void lvgl_set_rotation(lv_display_t *disp, u_int16_t rotation);

// Changes to an object that the app asks for. See screen.c.
void lvgl_label_set_text(lv_obj_t *obj, const char *text);
void lvgl_obj_add_state(lv_obj_t *obj, lv_state_t state);

/**
 * @brief Set the text of an object
 *
 * @param name The name of the object
 * @param text The text to set
 * @return void
 */
void ui_set_text(const char *name, const char *text);

/**
 * @brief Get the object with the given name
 *
 * @param name The name of the object
 * @return lv_obj_t* The object with the given name
 */
lv_obj_t *ui_get_obj(const char *name);

/**
 * @brief Get the style with the given name
 *
 * @param name The name of the style
 * @return lv_style_t* The style with the given name
 */
lv_style_t *ui_get_style(const char *name);

/**
 * @brief Get the image with the given name
 *
 * @param name The name of the image
 * @return const lv_img_dsc_t* The image with the given name
 */
const lv_img_dsc_t *ui_get_image(const char *name);

/**
 * @brief Get the current screen name
 *
 * @return const char* The name of the current screen
 */
const char *ui_get_current_screen();

#endif // SCREEN_H
