// The runtime of lush. The program follows after it.
//
// Memory: strings and arrays count their references. A function borrows its arguments, and
// returns a new reference that the caller owns. The exceptions take over the reference of the
// value: strSet, arrSet, arrAdd and arrPut. Every variable owns a reference, and none of them
// is ever NULL. A string never changes, an array only while it has a single reference.

#include <errno.h>
#include <fcntl.h>
#include <poll.h>
#include <signal.h>
#include <stdarg.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <sys/types.h>
#include <sys/wait.h>
#include <unistd.h>

// not every program uses all of it
#if defined(__GNUC__) || defined(__clang__)
#pragma GCC diagnostic ignored "-Wunused-function"
#endif
// gcc doesn't know that the literals and empty values are never freed
#if defined(__GNUC__) && !defined(__clang__)
#pragma GCC diagnostic ignored "-Wfree-nonheap-object"
#pragma GCC diagnostic ignored "-Warray-bounds"
#endif

// literals and the empty values live forever
#define LSH_STATIC (-1)

typedef struct {
  int64_t refs;
  int64_t len;   // in bytes
  int64_t chars; // the length in characters, -1 until somebody asks for it
  char b[];      // ends with a NUL that len doesn't count, there are none inside
} lsh_str;

typedef union {
  int64_t i; // an int, or 0 and 1 for a bool
  lsh_str *s;
} lsh_val;

typedef struct {
  int64_t refs;
  int64_t len;
  int64_t cap;
  char kind; // i, b or s, the type of the elements
  lsh_val v[];
} lsh_arr;

static lsh_str lsh_empty = {LSH_STATIC, 0, 0, ""};
static lsh_arr lsh_noInts = {LSH_STATIC, 0, 0, 'i', {}};
static lsh_arr lsh_noBools = {LSH_STATIC, 0, 0, 'b', {}};
static lsh_arr lsh_noStrs = {LSH_STATIC, 0, 0, 's', {}};

// the message of the call that failed
static lsh_str *lsh_err = &lsh_empty;
static lsh_arr *lsh_args = &lsh_noStrs;

// the last position in a string that isn't ASCII, a loop over its characters goes on from there
static struct {
  const lsh_str *s;
  int64_t chars, bytes;
} lsh_pos;

// ---- memory

static void *lsh_alloc(void *old, int64_t size) {
  void *p = realloc(old, (size_t)size);
  if (!p) {
    fputs("out of memory\n", stderr);
    exit(2);
  }
  return p;
}

// newStr returns a string of len bytes, the caller fills them
static lsh_str *lsh_newStr(int64_t len) {
  lsh_str *s = lsh_alloc(NULL, (int64_t)sizeof(lsh_str) + len + 1);
  s->refs = 1;
  s->len = len;
  s->chars = -1;
  s->b[len] = 0;
  return s;
}

static lsh_str *lsh_strOf(const char *b, int64_t len) {
  lsh_str *s = lsh_newStr(len);
  memcpy(s->b, b, (size_t)len);
  return s;
}

static lsh_str *lsh_text(const char *c) { return lsh_strOf(c, (int64_t)strlen(c)); }

static lsh_str *lsh_strKeep(lsh_str *s) {
  if (s->refs != LSH_STATIC) s->refs++;
  return s;
}

static void lsh_strDrop(lsh_str *s) {
  if (s->refs == LSH_STATIC || --s->refs > 0) return;
  if (lsh_pos.s == s) lsh_pos.s = NULL;
  free(s);
}

static void lsh_strSet(lsh_str **var, lsh_str *s) {
  lsh_str *old = *var;
  *var = s;
  lsh_strDrop(old);
}

// strTake moves the value out of a variable that isn't read again
static lsh_str *lsh_strTake(lsh_str **var) {
  lsh_str *s = *var;
  *var = &lsh_empty;
  return s;
}

static lsh_arr *lsh_noneOf(char kind) {
  return kind == 's' ? &lsh_noStrs : kind == 'i' ? &lsh_noInts : &lsh_noBools;
}

// newArr returns an array without elements that has room for cap of them
static lsh_arr *lsh_newArr(char kind, int64_t cap) {
  lsh_arr *a = lsh_alloc(NULL, (int64_t)sizeof(lsh_arr) + cap * (int64_t)sizeof(lsh_val));
  a->refs = 1;
  a->len = 0;
  a->cap = cap;
  a->kind = kind;
  return a;
}

static lsh_arr *lsh_arrKeep(lsh_arr *a) {
  if (a->refs != LSH_STATIC) a->refs++;
  return a;
}

static void lsh_arrDrop(lsh_arr *a) {
  if (a->refs == LSH_STATIC || --a->refs > 0) return;
  if (a->kind == 's') {
    for (int64_t i = 0; i < a->len; i++) lsh_strDrop(a->v[i].s);
  }
  free(a);
}

static void lsh_arrSet(lsh_arr **var, lsh_arr *a) {
  lsh_arr *old = *var;
  *var = a;
  lsh_arrDrop(old);
}

static lsh_arr *lsh_arrTake(lsh_arr **var) {
  lsh_arr *a = *var;
  *var = lsh_noneOf(a->kind);
  return a;
}

static lsh_arr *lsh_arrCopy(lsh_arr *a, int64_t from, int64_t to, int64_t cap) {
  lsh_arr *c = lsh_newArr(a->kind, cap);
  c->len = to - from;
  for (int64_t i = 0; i < c->len; i++) {
    c->v[i] = a->v[from + i];
    if (a->kind == 's') lsh_strKeep(c->v[i].s);
  }
  return c;
}

// arrOwn makes the array of a variable safe to change: nothing else sees it, and there is room
// for len elements
static void lsh_arrOwn(lsh_arr **var, int64_t len) {
  lsh_arr *a = *var;
  int64_t cap = len > a->len ? len + len / 2 + 2 : a->len;
  if (a->refs != 1) {
    lsh_arrSet(var, lsh_arrCopy(a, 0, a->len, cap));
  } else if (len > a->cap) {
    a = lsh_alloc(a, (int64_t)sizeof(lsh_arr) + cap * (int64_t)sizeof(lsh_val));
    a->cap = cap;
    *var = a;
  }
}

// ---- errors

// fail sets the error of a function that can fail, use it as return lsh_fail(...)
static bool lsh_fail(const char *format, ...) {
  va_list ap;
  va_start(ap, format);
  int len = vsnprintf(NULL, 0, format, ap);
  va_end(ap);
  lsh_str *s = lsh_newStr(len);
  va_start(ap, format);
  vsnprintf(s->b, (size_t)len + 1, format, ap);
  va_end(ap);
  lsh_strSet(&lsh_err, s);
  return false;
}

static void lsh_checkIndex(int64_t i, int64_t len, const char *location) {
  if (i >= 0 && i < len) return;
  fprintf(stderr, "%s: index out of range [%lld] with length %lld\n", location, (long long)i, (long long)len);
  exit(2);
}

static void lsh_checkSlice(int64_t from, int64_t to, int64_t len, const char *location) {
  if (from >= 0 && from <= to && to <= len) return;
  fprintf(stderr, "%s: slice bounds out of range [%lld:%lld] with length %lld\n", location, (long long)from, (long long)to, (long long)len);
  exit(2);
}

// ---- ints, they wrap around

static int64_t lsh_add(int64_t a, int64_t b) { return (int64_t)((uint64_t)a + (uint64_t)b); }
static int64_t lsh_sub(int64_t a, int64_t b) { return (int64_t)((uint64_t)a - (uint64_t)b); }
static int64_t lsh_mul(int64_t a, int64_t b) { return (int64_t)((uint64_t)a * (uint64_t)b); }

static void lsh_checkDivisor(int64_t b, const char *location) {
  if (b != 0) return;
  fprintf(stderr, "%s: division by zero\n", location);
  exit(2);
}

// the CPU fails for the smallest int divided by -1
static int64_t lsh_div(int64_t a, int64_t b, const char *location) {
  lsh_checkDivisor(b, location);
  return b == -1 ? lsh_sub(0, a) : a / b;
}

static int64_t lsh_mod(int64_t a, int64_t b, const char *location) {
  lsh_checkDivisor(b, location);
  return b == -1 ? 0 : a % b;
}

// ---- strings, they are UTF-8 and count characters

// charSize returns the bytes of the character at p, an invalid byte is a character of its own.
// Like glibc and the sh scripts, it takes sequences of up to 6 bytes, but no overlong forms and
// no surrogates.
static int lsh_charSize(const char *p, int64_t len) {
  static const uint32_t smallest[] = {0, 0, 0x80, 0x800, 0x10000, 0x200000, 0x4000000};
  unsigned char c = (unsigned char)p[0];
  if (c < 0xc2 || c > 0xfd) return 1;
  int size = c < 0xe0 ? 2 : c < 0xf0 ? 3 : c < 0xf8 ? 4 : c < 0xfc ? 5 : 6;
  if (size > len) return 1;
  uint32_t code = c & (0x7fu >> size);
  for (int i = 1; i < size; i++) {
    if ((p[i] & 0xc0) != 0x80) return 1;
    code = code << 6 | (p[i] & 0x3f);
  }
  return code < smallest[size] || (code >= 0xd800 && code <= 0xdfff) ? 1 : size;
}

static int64_t lsh_strLen(lsh_str *s) {
  if (s->chars < 0) {
    int64_t chars = 0;
    for (int64_t i = 0; i < s->len; chars++) i += lsh_charSize(s->b + i, s->len - i);
    s->chars = chars;
  }
  return s->chars;
}

// strAt returns the byte where a character starts
static int64_t lsh_strAt(lsh_str *s, int64_t index) {
  if (lsh_strLen(s) == s->len) return index;
  if (lsh_pos.s != s || lsh_pos.chars > index) {
    lsh_pos.s = s;
    lsh_pos.chars = lsh_pos.bytes = 0;
  }
  for (; lsh_pos.chars < index; lsh_pos.chars++) {
    lsh_pos.bytes += lsh_charSize(s->b + lsh_pos.bytes, s->len - lsh_pos.bytes);
  }
  return lsh_pos.bytes;
}

static lsh_str *lsh_strIndex(lsh_str *s, int64_t i, const char *location) {
  lsh_checkIndex(i, lsh_strLen(s), location);
  int64_t at = lsh_strAt(s, i);
  return lsh_strOf(s->b + at, lsh_charSize(s->b + at, s->len - at));
}

static lsh_str *lsh_strSlice(lsh_str *s, int64_t from, int64_t to, const char *location) {
  lsh_checkSlice(from, to, lsh_strLen(s), location);
  int64_t start = lsh_strAt(s, from);
  return lsh_strOf(s->b + start, lsh_strAt(s, to) - start);
}

static lsh_arr *lsh_strChars(lsh_str *s) {
  lsh_arr *a = lsh_newArr('s', lsh_strLen(s));
  for (int64_t i = 0; i < s->len;) {
    int size = lsh_charSize(s->b + i, s->len - i);
    a->v[a->len++].s = lsh_strOf(s->b + i, size);
    i += size;
  }
  return a;
}

static bool lsh_strEqual(lsh_str *a, lsh_str *b) {
  return a->len == b->len && memcmp(a->b, b->b, (size_t)a->len) == 0;
}

// strFind returns the byte where sub starts in s, from the byte from on, and -1 without it
static int64_t lsh_strFind(lsh_str *s, lsh_str *sub, int64_t from) {
  if (sub->len == 0) return from;
  while (from + sub->len <= s->len) {
    const char *p = memchr(s->b + from, sub->b[0], (size_t)(s->len - sub->len - from + 1));
    if (!p) return -1;
    if (memcmp(p, sub->b, (size_t)sub->len) == 0) return p - s->b;
    from = p - s->b + 1;
  }
  return -1;
}

// ---- building strings

typedef struct {
  char *b;
  int64_t len, cap;
} lsh_buf;

static void lsh_put(lsh_buf *b, const char *p, int64_t len) {
  if (b->len + len > b->cap) {
    b->cap = (b->len + len) * 2 + 64;
    b->b = lsh_alloc(b->b, b->cap);
  }
  if (len > 0) memcpy(b->b + b->len, p, (size_t)len);
  b->len += len;
}

static void lsh_putStr(lsh_buf *b, lsh_str *s) { lsh_put(b, s->b, s->len); }

static void lsh_putInt(lsh_buf *b, int64_t i) {
  char text[24];
  lsh_put(b, text, snprintf(text, sizeof text, "%lld", (long long)i));
}

static void lsh_putBool(lsh_buf *b, bool v) { lsh_put(b, v ? "true" : "false", v ? 4 : 5); }

static void lsh_putVal(lsh_buf *b, char kind, lsh_val v) {
  if (kind == 's') lsh_putStr(b, v.s);
  if (kind == 'i') lsh_putInt(b, v.i);
  if (kind == 'b') lsh_putBool(b, v.i);
}

// clean returns the bytes without NULs, a string can't hold any
static lsh_str *lsh_clean(const char *b, int64_t len) {
  if (len == 0) return &lsh_empty;
  lsh_str *s = lsh_strOf(b, len);
  if (!memchr(b, 0, (size_t)len)) return s;
  s->len = 0;
  for (int64_t i = 0; i < len; i++) {
    if (b[i]) s->b[s->len++] = b[i];
  }
  s->b[s->len] = 0;
  return s;
}

static lsh_str *lsh_bufStr(lsh_buf *b) {
  lsh_str *s = lsh_clean(b->b, b->len);
  free(b->b);
  *b = (lsh_buf){0};
  return s;
}

// putAll adds values, kinds has a letter for each: i int64_t, b bool or s lsh_str *
static void lsh_putAll(lsh_buf *b, const char *sep, const char *kinds, va_list ap) {
  for (const char *k = kinds; *k; k++) {
    if (k > kinds) lsh_put(b, sep, (int64_t)strlen(sep));
    if (*k == 's') lsh_putStr(b, va_arg(ap, lsh_str *));
    if (*k == 'i') lsh_putInt(b, va_arg(ap, int64_t));
    if (*k == 'b') lsh_putBool(b, va_arg(ap, int));
  }
}

static lsh_str *lsh_concat(const char *kinds, ...) {
  lsh_buf b = {0};
  va_list ap;
  va_start(ap, kinds);
  lsh_putAll(&b, "", kinds, ap);
  va_end(ap);
  return lsh_bufStr(&b);
}

static lsh_str *lsh_valStr(char kind, lsh_val v) {
  if (kind == 's') return lsh_strKeep(v.s);
  lsh_buf b = {0};
  lsh_putVal(&b, kind, v);
  return lsh_bufStr(&b);
}

static lsh_str *lsh_intStr(int64_t i) { return lsh_valStr('i', (lsh_val){.i = i}); }
static lsh_str *lsh_boolStr(bool v) { return lsh_valStr('b', (lsh_val){.i = v}); }

// lines splits a text into its lines, the last one doesn't need a newline
static lsh_arr *lsh_lines(lsh_str *s) {
  int64_t count = 1;
  for (int64_t i = 0; i < s->len; i++) count += s->b[i] == '\n';
  lsh_arr *a = lsh_newArr('s', count);
  for (int64_t i = 0; i < s->len;) {
    const char *end = memchr(s->b + i, '\n', (size_t)(s->len - i));
    int64_t len = end ? end - s->b - i : s->len - i;
    a->v[a->len++].s = lsh_strOf(s->b + i, len);
    i += len + 1;
  }
  return a;
}

static lsh_str *lsh_env(const char *name) {
  const char *value = getenv(name);
  return value ? lsh_text(value) : &lsh_empty;
}

// ---- arrays

static lsh_arr *lsh_arrOf(char kind, int64_t len, const lsh_val *values) {
  lsh_arr *a = lsh_newArr(kind, len);
  memcpy(a->v, values, (size_t)len * sizeof(lsh_val));
  a->len = len;
  return a;
}

// arrAdd adds a value to the end
static void lsh_arrAdd(lsh_arr **var, lsh_val value) {
  lsh_arrOwn(var, (*var)->len + 1);
  (*var)->v[(*var)->len++] = value;
}

static void lsh_arrAddAll(lsh_arr **var, lsh_arr *values) {
  for (int64_t i = 0; i < values->len; i++) {
    lsh_arrAdd(var, (lsh_val){.s = lsh_valStr(values->kind, values->v[i])});
  }
}

// arrPut replaces the element at i
static void lsh_arrPut(lsh_arr **var, int64_t i, lsh_val value, const char *location) {
  lsh_checkIndex(i, (*var)->len, location);
  lsh_arrOwn(var, (*var)->len);
  lsh_val old = (*var)->v[i];
  (*var)->v[i] = value;
  if ((*var)->kind == 's') lsh_strDrop(old.s);
}

static lsh_val lsh_arrIndex(lsh_arr *a, int64_t i, const char *location) {
  lsh_checkIndex(i, a->len, location);
  return a->v[i];
}

static lsh_arr *lsh_arrSlice(lsh_arr *a, int64_t from, int64_t to, const char *location) {
  lsh_checkSlice(from, to, a->len, location);
  return lsh_arrCopy(a, from, to, to - from);
}

// arrText is the text that println writes, like [1 2 3]
static lsh_str *lsh_arrText(lsh_arr *a) {
  lsh_buf b = {0};
  lsh_put(&b, "[", 1);
  for (int64_t i = 0; i < a->len; i++) {
    if (i > 0) lsh_put(&b, " ", 1);
    lsh_putVal(&b, a->kind, a->v[i]);
  }
  lsh_put(&b, "]", 1);
  return lsh_bufStr(&b);
}

static lsh_arr *lsh_arrStrs(lsh_arr *a) {
  lsh_arr *s = lsh_newArr('s', a->len);
  lsh_arrAddAll(&s, a);
  return s;
}

// ---- reading ints and bools

static bool lsh_parseInt(lsh_str *s, int64_t *result) {
  const char *p = s->b;
  bool negative = *p == '-';
  if (*p == '-' || *p == '+') p++;
  if (!*p || p[strspn(p, "0123456789")]) return lsh_fail("\"%s\" is not an int", s->b);

  uint64_t value = 0, largest = negative ? (uint64_t)INT64_MAX + 1 : INT64_MAX;
  for (; *p; p++) {
    unsigned digit = (unsigned)(*p - '0');
    if (value > (largest - digit) / 10) return lsh_fail("\"%s\" is out of the int range", s->b);
    value = value * 10 + digit;
  }
  *result = (int64_t)(negative ? 0 - value : value);
  return true;
}

static bool lsh_parseBool(lsh_str *s, bool *result) {
  if (strcmp(s->b, "true") != 0 && strcmp(s->b, "false") != 0) return lsh_fail("\"%s\" is not a bool", s->b);
  *result = s->b[0] == 't';
  return true;
}

static bool lsh_parseAll(char kind, lsh_arr *a, lsh_arr **result) {
  lsh_arr *values = lsh_newArr(kind, a->len);
  for (int64_t i = 0; i < a->len; i++) {
    int64_t n = 0;
    bool b = false;
    if (!(kind == 'i' ? lsh_parseInt(a->v[i].s, &n) : lsh_parseBool(a->v[i].s, &b))) {
      lsh_arrDrop(values);
      return lsh_fail("index %lld: %s", (long long)i, lsh_err->b);
    }
    lsh_arrAdd(&values, (lsh_val){.i = kind == 'i' ? n : b});
  }
  lsh_arrSet(result, values);
  return true;
}

static bool lsh_parseInts(lsh_arr *a, lsh_arr **result) { return lsh_parseAll('i', a, result); }
static bool lsh_parseBools(lsh_arr *a, lsh_arr **result) { return lsh_parseAll('b', a, result); }

// ---- files

// write writes everything to fd, without a buffer in between: the output keeps its order with
// the one of the commands
static bool lsh_write(int fd, const char *b, int64_t len) {
  while (len > 0) {
    ssize_t n = write(fd, b, (size_t)len);
    if (n >= 0) {
      b += n;
      len -= n;
    } else if (errno == EAGAIN) {
      // somebody who shares the terminal or pipe made it nonblocking
      poll(&(struct pollfd){.fd = fd, .events = POLLOUT}, 1, -1);
    } else if (errno != EINTR) {
      return false;
    }
  }
  return true;
}

// readAll adds everything from fd to the buffer
static bool lsh_readAll(int fd, lsh_buf *b) {
  char part[65536];
  for (;;) {
    ssize_t n = read(fd, part, sizeof part);
    if (n == 0) return true;
    if (n > 0) lsh_put(b, part, n);
    if (n < 0 && errno != EINTR) return false;
  }
}

static void lsh_print(int fd, const char *end, const char *kinds, ...) {
  lsh_buf b = {0};
  va_list ap;
  va_start(ap, kinds);
  lsh_putAll(&b, " ", kinds, ap);
  va_end(ap);
  lsh_put(&b, end, (int64_t)strlen(end));
  // like in a shell, the program goes on
  if (!lsh_write(fd, b.b, b.len) && fd != 2) fprintf(stderr, "write error: %s\n", strerror(errno));
  free(b.b);
}

static bool lsh_readFile(lsh_str *path, lsh_str **text) {
  lsh_buf b = {0};
  int fd = open(path->b, O_RDONLY | O_CLOEXEC);
  bool ok = fd >= 0 && lsh_readAll(fd, &b);
  int error = errno;
  if (fd >= 0) close(fd);
  lsh_strSet(text, lsh_bufStr(&b));
  return ok || lsh_fail("can't read %s: %s", path->b, strerror(error));
}

// writeFile takes O_TRUNC or O_APPEND, when it fails errno has the reason
static bool lsh_writeFile(lsh_str *path, lsh_str *text, int mode) {
  int fd = open(path->b, O_WRONLY | O_CREAT | O_CLOEXEC | mode, 0666);
  if (fd < 0) return false;
  bool ok = lsh_write(fd, text->b, text->len);
  int error = errno;
  bool closed = close(fd) == 0;
  if (!ok) errno = error;
  return ok && closed;
}
