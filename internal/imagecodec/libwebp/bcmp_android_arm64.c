#include <stddef.h>

/* Android Bionic does not export the legacy bcmp symbol used by optimized
 * libwebp objects. Keep the comparison semantics without relying on libc. */
int bcmp(const void *left, const void *right, size_t count) {
  const unsigned char *a = (const unsigned char *)left;
  const unsigned char *b = (const unsigned char *)right;
  for (size_t i = 0; i < count; ++i) {
    if (a[i] != b[i]) {
      return 1;
    }
  }
  return 0;
}
