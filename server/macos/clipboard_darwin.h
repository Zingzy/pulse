#ifndef PULSE_CLIPBOARD_DARWIN_H
#define PULSE_CLIPBOARD_DARWIN_H

#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

// Returns [NSPasteboard.generalPasteboard changeCount].
int64_t pulse_darwin_pasteboard_change_count(void);

// Reads UTF-8 text from NSPasteboardTypeString (capped at max_bytes).
// On return > 0, caller must free(*out_utf8). Returns 0 if empty, -1 on error.
int32_t pulse_darwin_pasteboard_read_string(char **out_utf8, int32_t max_bytes);

// Clears generalPasteboard and writes UTF-8 text for NSPasteboardTypeString.
// Returns 0 on success, -1 on error.
int32_t pulse_darwin_pasteboard_write_string(const char *utf8, int32_t len);

#ifdef __cplusplus
}
#endif

#endif // PULSE_CLIPBOARD_DARWIN_H
