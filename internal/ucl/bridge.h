#include <stddef.h>

#define PD_DOCUMENT_LIMIT (4 * 1024 * 1024)

enum pd_mode { PD_CONFIG, PD_QUEUE, PD_MANIFEST };

struct pd_result {
	char *json;
	size_t len;
	char error[512];
};

/* The caller owns the input and must free result.json, even on error. */
struct pd_result pd_parse(char *input, size_t len, enum pd_mode mode,
    const char *path, const char *dir);
