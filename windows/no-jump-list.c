/*
 * no-jump-list.c: stub jump list functions for Windows executables
 * that don't update the jump list.
 */

#include "putty.h"

void add_session_to_jumplist(const char * const sessionname) {}
void remove_session_from_jumplist(const char * const sessionname) {}
void clear_jumplist(void) {}
void set_window_app_user_model_props(HWND hwnd, bool set) {}
