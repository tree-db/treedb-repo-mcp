//go:build ignore

/*
 * treedb-cli: Zero-dependency POSIX C99 Unix-socket CLI shim for treedb-repo-mcp.
 *
 * Talks directly to POST /cli/query and POST /cli/graph on a running
 * treedb-repo-mcp daemon over AF_UNIX to avoid Go runtime startup overhead,
 * and transparently falls back via execvp to treedb-repo-mcp whenever --direct
 * or --config is set, an unsupported subcommand/flag is used, or no daemon
 * socket is listening.
 */

#define _POSIX_C_SOURCE 200809L

#include <ctype.h>
#include <errno.h>
#include <limits.h>
#include <signal.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/time.h>
#include <sys/un.h>
#include <unistd.h>

#define MAX_RESPONSE_BYTES (16u * 1024u * 1024u)
#define MAX_DEFAULT_SOCK_LEN 92u
#define READ_CHUNK_BYTES 8192u

/* Growable byte buffer. */
typedef struct {
    char *data;
    size_t len;
    size_t cap;
} buf_t;

static void buf_init(buf_t *b) {
    b->data = NULL;
    b->len = 0;
    b->cap = 0;
}

static void buf_free(buf_t *b) {
    free(b->data);
    b->data = NULL;
    b->len = 0;
    b->cap = 0;
}

static bool buf_reserve(buf_t *b, size_t extra) {
    if (extra > SIZE_MAX - b->len - 1) {
        return false;
    }
    size_t needed = b->len + extra + 1;
    if (needed <= b->cap) {
        return true;
    }
    size_t new_cap = b->cap ? b->cap : 256;
    while (new_cap < needed) {
        if (new_cap > SIZE_MAX / 2) {
            new_cap = needed;
            break;
        }
        new_cap *= 2;
    }
    char *p = (char *)realloc(b->data, new_cap);
    if (!p) {
        return false;
    }
    b->data = p;
    b->cap = new_cap;
    return true;
}

static bool buf_append(buf_t *b, const char *s, size_t n) {
    if (!buf_reserve(b, n)) {
        return false;
    }
    if (n > 0) {
        memcpy(b->data + b->len, s, n);
        b->len += n;
    }
    b->data[b->len] = '\0';
    return true;
}

static bool buf_append_str(buf_t *b, const char *s) {
    return buf_append(b, s, strlen(s));
}

static bool buf_append_char(buf_t *b, char c) {
    return buf_append(b, &c, 1);
}

/* Strict RFC 8259 JSON string encoding (with surrounding quotes). */
static bool buf_append_json_string(buf_t *b, const char *s, size_t len) {
    static const char hex[] = "0123456789abcdef";
    if (!buf_append_char(b, '"')) {
        return false;
    }
    for (size_t i = 0; i < len; i++) {
        unsigned char c = (unsigned char)s[i];
        switch (c) {
            case '"':
                if (!buf_append(b, "\\\"", 2)) return false;
                break;
            case '\\':
                if (!buf_append(b, "\\\\", 2)) return false;
                break;
            case '\b':
                if (!buf_append(b, "\\b", 2)) return false;
                break;
            case '\f':
                if (!buf_append(b, "\\f", 2)) return false;
                break;
            case '\n':
                if (!buf_append(b, "\\n", 2)) return false;
                break;
            case '\r':
                if (!buf_append(b, "\\r", 2)) return false;
                break;
            case '\t':
                if (!buf_append(b, "\\t", 2)) return false;
                break;
            default:
                if (c < 0x20) {
                    char esc[6];
                    esc[0] = '\\';
                    esc[1] = 'u';
                    esc[2] = '0';
                    esc[3] = '0';
                    esc[4] = hex[(c >> 4) & 0x0f];
                    esc[5] = hex[c & 0x0f];
                    if (!buf_append(b, esc, 6)) return false;
                } else {
                    if (!buf_append_char(b, (char)c)) return false;
                }
                break;
        }
    }
    return buf_append_char(b, '"');
}

static bool json_add_str_field(buf_t *b, bool *first, const char *key, const char *val, size_t val_len, bool omit_empty) {
    if (omit_empty && val_len == 0) {
        return true;
    }
    if (!*first) {
        if (!buf_append_char(b, ',')) return false;
    }
    *first = false;
    if (!buf_append_json_string(b, key, strlen(key))) return false;
    if (!buf_append_char(b, ':')) return false;
    return buf_append_json_string(b, val ? val : "", val_len);
}

static bool json_add_cstr_field(buf_t *b, bool *first, const char *key, const char *val, bool omit_empty) {
    size_t len = val ? strlen(val) : 0;
    return json_add_str_field(b, first, key, val, len, omit_empty);
}

static bool json_add_int_field(buf_t *b, bool *first, const char *key, int val, bool omit_zero) {
    if (omit_zero && val == 0) {
        return true;
    }
    if (!*first) {
        if (!buf_append_char(b, ',')) return false;
    }
    *first = false;
    if (!buf_append_json_string(b, key, strlen(key))) return false;
    char num[32];
    int n = snprintf(num, sizeof(num), ":%d", val);
    if (n <= 0 || (size_t)n >= sizeof(num)) {
        return false;
    }
    return buf_append(b, num, (size_t)n);
}

static bool json_add_bool_field(buf_t *b, bool *first, const char *key, bool val, bool omit_false) {
    if (omit_false && !val) {
        return true;
    }
    if (!*first) {
        if (!buf_append_char(b, ',')) return false;
    }
    *first = false;
    if (!buf_append_json_string(b, key, strlen(key))) return false;
    return buf_append_str(b, val ? ":true" : ":false");
}

/* Portable ASCII case-insensitive helpers. */
static int ascii_tolower(unsigned char c) {
    return (c >= 'A' && c <= 'Z') ? (c - 'A' + 'a') : (int)c;
}

static bool ascii_ieq_n(const char *a, const char *b, size_t n) {
    for (size_t i = 0; i < n; i++) {
        if (ascii_tolower((unsigned char)a[i]) != ascii_tolower((unsigned char)b[i])) {
            return false;
        }
    }
    return true;
}

static const char *find_bytes(const char *hay, size_t hlen, const char *needle, size_t nlen) {
    if (nlen == 0) {
        return hay;
    }
    if (nlen > hlen) {
        return NULL;
    }
    size_t limit = hlen - nlen;
    for (size_t i = 0; i <= limit; i++) {
        if (hay[i] == needle[0] && memcmp(hay + i, needle, nlen) == 0) {
            return hay + i;
        }
    }
    return NULL;
}

/* Fallback exec to full treedb-repo-mcp binary, preserving argv[1..] unmodified. */
static void fallback_exec(int argc, char **argv) {
    (void)signal(SIGPIPE, SIG_DFL);

    const char *env_bin = getenv("TREEDB_REPO_MCP_BIN");
    if (env_bin != NULL && env_bin[0] != '\0') {
        execvp(env_bin, argv);
        fprintf(stderr, "treedb-cli: failed to exec %s: %s\n", env_bin, strerror(errno));
        _exit(127);
    }

    if (argc > 0 && argv[0] != NULL) {
        const char *slash = strrchr(argv[0], '/');
        if (slash != NULL) {
            size_t dir_len = (size_t)(slash - argv[0] + 1);
            const char *name = "treedb-repo-mcp";
            size_t name_len = strlen(name);
            char *sibling = (char *)malloc(dir_len + name_len + 1);
            if (sibling != NULL) {
                memcpy(sibling, argv[0], dir_len);
                memcpy(sibling + dir_len, name, name_len + 1);
                if (access(sibling, X_OK) == 0) {
                    execv(sibling, argv);
                }
                free(sibling);
            }
        }
    }

    execvp("treedb-repo-mcp", argv);
    fprintf(stderr, "treedb-cli: failed to exec treedb-repo-mcp: %s\n", strerror(errno));
    _exit(127);
}

static bool parse_bool_val(const char *s, bool *out) {
    if (strcmp(s, "1") == 0 || strcmp(s, "t") == 0 || strcmp(s, "T") == 0 ||
        strcmp(s, "true") == 0 || strcmp(s, "TRUE") == 0 || strcmp(s, "True") == 0) {
        *out = true;
        return true;
    }
    if (strcmp(s, "0") == 0 || strcmp(s, "f") == 0 || strcmp(s, "F") == 0 ||
        strcmp(s, "false") == 0 || strcmp(s, "FALSE") == 0 || strcmp(s, "False") == 0) {
        *out = false;
        return true;
    }
    return false;
}

static bool parse_int_val(const char *s, int *out) {
    if (s == NULL || s[0] == '\0' || isspace((unsigned char)s[0])) {
        return false;
    }
    size_t i = (s[0] == '+' || s[0] == '-') ? 1 : 0;
    if (!isdigit((unsigned char)s[i])) {
        return false;
    }
    /* Fall back to Go's flag.Int (strconv.ParseInt base 0) for 010/0x10/0b10/0o10/etc. */
    if (s[i] == '0' && s[i + 1] != '\0') {
        return false;
    }
    errno = 0;
    char *end = NULL;
    long v = strtol(s, &end, 10);
    if (errno != 0 || end == s || *end != '\0' || v < INT_MIN || v > INT_MAX) {
        return false;
    }
    *out = (int)v;
    return true;
}

static bool write_all(int fd, const char *buf, size_t len) {
    size_t off = 0;
    while (off < len) {
        ssize_t n = write(fd, buf + off, len - off);
        if (n < 0) {
            if (errno == EINTR) {
                continue;
            }
            return false;
        }
        if (n == 0) {
            return false;
        }
        off += (size_t)n;
    }
    return true;
}

static bool decode_chunked(const char *src, size_t src_len, buf_t *out) {
    size_t pos = 0;
    while (pos < src_len) {
        const char *crlf = find_bytes(src + pos, src_len - pos, "\r\n", 2);
        if (!crlf) {
            return false;
        }
        size_t line_len = (size_t)(crlf - (src + pos));
        /* Parse hex chunk size, stopping at ';' (chunk extension) or whitespace. */
        size_t chunk_size = 0;
        size_t digits = 0;
        for (size_t i = 0; i < line_len; i++) {
            char c = src[pos + i];
            if (c == ';' || c == ' ' || c == '\t') {
                break;
            }
            size_t d = 0;
            if (c >= '0' && c <= '9') {
                d = (size_t)(c - '0');
            } else if (c >= 'a' && c <= 'f') {
                d = (size_t)(c - 'a' + 10);
            } else if (c >= 'A' && c <= 'F') {
                d = (size_t)(c - 'A' + 10);
            } else {
                return false;
            }
            if (chunk_size > (MAX_RESPONSE_BYTES - d) / 16u) {
                return false;
            }
            chunk_size = chunk_size * 16u + d;
            digits++;
        }
        if (digits == 0) {
            return false;
        }
        pos = (size_t)(crlf - src) + 2;
        if (chunk_size == 0) {
            return true;
        }
        if (chunk_size > src_len - pos) {
            return false;
        }
        if (out->len + chunk_size > MAX_RESPONSE_BYTES) {
            return false;
        }
        if (!buf_append(out, src + pos, chunk_size)) {
            return false;
        }
        pos += chunk_size;
        if (src_len - pos < 2 || src[pos] != '\r' || src[pos + 1] != '\n') {
            return false;
        }
        pos += 2;
    }
    return false;
}

static bool headers_have_chunked(const char *hdrs, size_t hdr_len) {
    size_t pos = 0;
    while (pos < hdr_len) {
        const char *eol = find_bytes(hdrs + pos, hdr_len - pos, "\r\n", 2);
        size_t line_len = eol ? (size_t)(eol - (hdrs + pos)) : (hdr_len - pos);
        const char *prefix = "transfer-encoding:";
        size_t plen = strlen(prefix);
        if (line_len >= plen && ascii_ieq_n(hdrs + pos, prefix, plen)) {
            const char *val = hdrs + pos + plen;
            size_t vlen = line_len - plen;
            const char *needle = "chunked";
            size_t nlen = strlen(needle);
            if (vlen >= nlen) {
                for (size_t i = 0; i <= vlen - nlen; i++) {
                    if (ascii_ieq_n(val + i, needle, nlen)) {
                        return true;
                    }
                }
            }
        }
        if (!eol) {
            break;
        }
        pos = (size_t)(eol - hdrs) + 2;
    }
    return false;
}

/*
 * Parse Content-Length header if present.
 * Returns: 1 if present and valid (*out_len set), 0 if absent, -1 if malformed.
 */
static int headers_get_content_length(const char *hdrs, size_t hdr_len, size_t *out_len) {
    size_t pos = 0;
    int found = 0;
    size_t parsed = 0;
    const char *prefix = "content-length:";
    size_t plen = strlen(prefix);

    while (pos < hdr_len) {
        const char *eol = find_bytes(hdrs + pos, hdr_len - pos, "\r\n", 2);
        size_t line_len = eol ? (size_t)(eol - (hdrs + pos)) : (hdr_len - pos);
        if (line_len >= plen && ascii_ieq_n(hdrs + pos, prefix, plen)) {
            const char *val = hdrs + pos + plen;
            size_t vlen = line_len - plen;
            while (vlen > 0 && (*val == ' ' || *val == '\t')) {
                val++;
                vlen--;
            }
            while (vlen > 0 && (val[vlen - 1] == ' ' || val[vlen - 1] == '\t')) {
                vlen--;
            }
            if (vlen == 0) {
                return -1;
            }
            size_t n = 0;
            for (size_t i = 0; i < vlen; i++) {
                if (!isdigit((unsigned char)val[i])) {
                    return -1;
                }
                size_t d = (size_t)(val[i] - '0');
                if (n > (SIZE_MAX - d) / 10u) {
                    return -1;
                }
                n = n * 10u + d;
            }
            if (found && n != parsed) {
                return -1;
            }
            found = 1;
            parsed = n;
        }
        if (!eol) {
            break;
        }
        pos = (size_t)(eol - hdrs) + 2;
    }
    if (found) {
        *out_len = parsed;
        return 1;
    }
    return 0;
}

/* Best-effort extraction of "error" string from {"error":"..."} JSON body. */
static bool extract_json_error(const char *body, size_t len, buf_t *out) {
    const char *key = "\"error\"";
    const char *p = find_bytes(body, len, key, strlen(key));
    if (!p) {
        return false;
    }
    const char *end = body + len;
    p += strlen(key);
    while (p < end && (*p == ' ' || *p == '\t' || *p == '\r' || *p == '\n')) p++;
    if (p >= end || *p != ':') return false;
    p++;
    while (p < end && (*p == ' ' || *p == '\t' || *p == '\r' || *p == '\n')) p++;
    if (p >= end || *p != '"') return false;
    p++;
    while (p < end && *p != '"') {
        if (*p == '\\' && p + 1 < end) {
            p++;
            switch (*p) {
                case '"':  if (!buf_append_char(out, '"')) return false; break;
                case '\\': if (!buf_append_char(out, '\\')) return false; break;
                case '/':  if (!buf_append_char(out, '/')) return false; break;
                case 'b':  if (!buf_append_char(out, '\b')) return false; break;
                case 'f':  if (!buf_append_char(out, '\f')) return false; break;
                case 'n':  if (!buf_append_char(out, '\n')) return false; break;
                case 'r':  if (!buf_append_char(out, '\r')) return false; break;
                case 't':  if (!buf_append_char(out, '\t')) return false; break;
                default:   if (!buf_append_char(out, *p)) return false; break;
            }
        } else {
            if (!buf_append_char(out, *p)) return false;
        }
        p++;
    }
    return (p < end && *p == '"' && out->len > 0);
}

typedef struct {
    const char *repo;
    const char *data_dir;
    const char *socket_path;
    bool direct;
    bool has_config;
} common_opts_t;

typedef struct {
    const char *target;
    const char *ref;
    const char *mode;
    const char *vector_mode;
    const char *operator_str;
    const char *query_mode;
    const char *fuzzy;
    int top_k;
    const char *top_dir;
    const char *ext;
    const char *lang;
    const char *kind;
    bool defs_only;
    const char *scope;
    const char *state;
    bool exclude_bots;
    int slop;
    const char *collection;
    const char *response_mode;
    int max_passage_runes;
    bool explain;
} query_opts_t;

typedef struct {
    const char *symbol;
    const char *target;
    const char *path;
    const char *ref;
    const char *mode;
    int depth;
    int top_k;
    bool include_body;
    bool no_tests;
} graph_opts_t;

/*
 * Split flag token (starting with '-' or '--') into name and optional '=value'.
 * Does not mutate argv.
 */
static bool split_flag(const char *arg, const char **name_out, size_t *name_len_out, const char **eq_val_out) {
    const char *p = arg + 1;
    if (*p == '-') {
        p++;
    }
    if (*p == '\0' || *p == '=') {
        return false;
    }
    const char *eq = strchr(p, '=');
    if (eq != NULL) {
        *name_out = p;
        *name_len_out = (size_t)(eq - p);
        *eq_val_out = eq + 1;
    } else {
        *name_out = p;
        *name_len_out = strlen(p);
        *eq_val_out = NULL;
    }
    return true;
}

static bool name_is(const char *name, size_t nlen, const char *lit) {
    size_t llen = strlen(lit);
    return nlen == llen && memcmp(name, lit, nlen) == 0;
}

static bool consume_string_flag(int argc, char **argv, int *idx, const char *eq_val, const char **out) {
    if (eq_val != NULL) {
        *out = eq_val;
        return true;
    }
    if (*idx + 1 >= argc) {
        return false;
    }
    (*idx)++;
    *out = argv[*idx];
    return true;
}

static bool consume_int_flag(int argc, char **argv, int *idx, const char *eq_val, int *out) {
    const char *raw = NULL;
    if (!consume_string_flag(argc, argv, idx, eq_val, &raw)) {
        return false;
    }
    return parse_int_val(raw, out);
}

static bool consume_bool_flag(const char *eq_val, bool *out) {
    if (eq_val == NULL) {
        *out = true;
        return true;
    }
    return parse_bool_val(eq_val, out);
}

/* Returns true if flag matched a common flag; sets *ok to false on parse error or forced fallback. */
static bool try_parse_common_flag(
    const char *name, size_t nlen, const char *eq_val,
    int argc, char **argv, int *idx,
    common_opts_t *common, bool *ok
) {
    *ok = true;
    if (name_is(name, nlen, "repo")) {
        *ok = consume_string_flag(argc, argv, idx, eq_val, &common->repo);
        return true;
    }
    if (name_is(name, nlen, "data-dir")) {
        *ok = consume_string_flag(argc, argv, idx, eq_val, &common->data_dir);
        return true;
    }
    if (name_is(name, nlen, "socket")) {
        *ok = consume_string_flag(argc, argv, idx, eq_val, &common->socket_path);
        return true;
    }
    if (name_is(name, nlen, "direct")) {
        if (!consume_bool_flag(eq_val, &common->direct)) {
            *ok = false;
        }
        return true;
    }
    if (name_is(name, nlen, "config")) {
        const char *cfg = NULL;
        *ok = consume_string_flag(argc, argv, idx, eq_val, &cfg);
        common->has_config = true;
        return true;
    }
    return false;
}

static void trim_ascii_range(const char *s, size_t len, const char **start_out, size_t *len_out) {
    size_t a = 0;
    while (a < len && isspace((unsigned char)s[a])) {
        a++;
    }
    size_t b = len;
    while (b > a && isspace((unsigned char)s[b - 1])) {
        b--;
    }
    *start_out = s + a;
    *len_out = b - a;
}

static bool resolve_socket_path(const common_opts_t *common, buf_t *sock_out) {
    if (common->socket_path != NULL && common->socket_path[0] != '\0') {
        return buf_append_str(sock_out, common->socket_path);
    }
    if (common->data_dir != NULL && common->data_dir[0] != '\0') {
        if (strstr(common->data_dir, "..") != NULL) {
            return false;
        }
        size_t dlen = strlen(common->data_dir);
        while (dlen > 1 && common->data_dir[dlen - 1] == '/') {
            dlen--;
        }
        if (!buf_append(sock_out, common->data_dir, dlen)) {
            return false;
        }
        if (dlen == 1 && common->data_dir[0] == '/') {
            if (!buf_append_str(sock_out, "daemon.sock")) return false;
        } else {
            if (!buf_append_str(sock_out, "/daemon.sock")) return false;
        }
        if (sock_out->len > MAX_DEFAULT_SOCK_LEN) {
            return false;
        }
        return true;
    }
    return false;
}

static bool build_query_json(const query_opts_t *qopts, const char *qtext, size_t qlen, buf_t *body) {
    bool first = true;
    if (!buf_append_char(body, '{')) return false;
    if (!json_add_cstr_field(body, &first, "target", qopts->target, true)) return false;
    if (!json_add_str_field(body, &first, "query", qtext, qlen, false)) return false;
    if (!json_add_cstr_field(body, &first, "ref", qopts->ref, true)) return false;
    if (!json_add_cstr_field(body, &first, "mode", qopts->mode, true)) return false;
    if (!json_add_cstr_field(body, &first, "vector_mode", qopts->vector_mode, true)) return false;
    if (!json_add_cstr_field(body, &first, "operator", qopts->operator_str, true)) return false;
    if (!json_add_cstr_field(body, &first, "query_mode", qopts->query_mode, true)) return false;
    if (!json_add_cstr_field(body, &first, "fuzzy", qopts->fuzzy, true)) return false;
    if (!json_add_int_field(body, &first, "top_k", qopts->top_k, true)) return false;
    if (!json_add_cstr_field(body, &first, "top_dir", qopts->top_dir, true)) return false;
    if (!json_add_cstr_field(body, &first, "ext", qopts->ext, true)) return false;
    if (!json_add_cstr_field(body, &first, "lang", qopts->lang, true)) return false;
    if (!json_add_cstr_field(body, &first, "kind", qopts->kind, true)) return false;
    if (!json_add_bool_field(body, &first, "defs_only", qopts->defs_only, true)) return false;
    if (!json_add_cstr_field(body, &first, "scope", qopts->scope, true)) return false;
    if (!json_add_cstr_field(body, &first, "state", qopts->state, true)) return false;
    if (!json_add_bool_field(body, &first, "exclude_bots", qopts->exclude_bots, true)) return false;
    if (!json_add_int_field(body, &first, "slop", qopts->slop, true)) return false;
    if (!json_add_cstr_field(body, &first, "collection", qopts->collection, true)) return false;
    if (!json_add_cstr_field(body, &first, "response_mode", qopts->response_mode, true)) return false;
    if (!json_add_int_field(body, &first, "max_passage_runes", qopts->max_passage_runes, true)) return false;
    if (!json_add_bool_field(body, &first, "explain", qopts->explain, true)) return false;
    return buf_append_char(body, '}');
}

static bool build_graph_json(const graph_opts_t *gopts, const char *sym, size_t sym_len, buf_t *body) {
    bool first = true;
    if (!buf_append_char(body, '{')) return false;
    if (!json_add_str_field(body, &first, "symbol", sym, sym_len, false)) return false;
    if (!json_add_cstr_field(body, &first, "target", gopts->target, true)) return false;
    if (!json_add_cstr_field(body, &first, "path", gopts->path, true)) return false;
    if (!json_add_cstr_field(body, &first, "ref", gopts->ref, true)) return false;
    if (!json_add_cstr_field(body, &first, "mode", gopts->mode, true)) return false;
    if (!json_add_int_field(body, &first, "depth", gopts->depth, true)) return false;
    if (!json_add_bool_field(body, &first, "include_body", gopts->include_body, true)) return false;
    if (!json_add_bool_field(body, &first, "include_tests", !gopts->no_tests, false)) return false;
    if (!json_add_int_field(body, &first, "top_k", gopts->top_k, true)) return false;
    return buf_append_char(body, '}');
}

int main(int argc, char **argv) {
    if (argc < 2) {
        fallback_exec(argc, argv);
    }

    bool is_query = (strcmp(argv[1], "query") == 0);
    bool is_graph = (strcmp(argv[1], "graph") == 0);
    if (!is_query && !is_graph) {
        fallback_exec(argc, argv);
    }

    common_opts_t common;
    memset(&common, 0, sizeof(common));
    common.repo = ".";

    query_opts_t qopts;
    memset(&qopts, 0, sizeof(qopts));
    qopts.target = "all";
    qopts.mode = "lexical";
    qopts.query_mode = "literal";
    qopts.top_k = 10;
    qopts.scope = "all";
    qopts.collection = "repo";

    graph_opts_t gopts;
    memset(&gopts, 0, sizeof(gopts));
    gopts.mode = "summary";
    gopts.top_k = 25;

    int pos_start = argc;
    for (int i = 2; i < argc; i++) {
        const char *arg = argv[i];
        if (arg[0] != '-' || arg[1] == '\0') {
            pos_start = i;
            break;
        }
        if (arg[1] == '-' && arg[2] == '\0') {
            pos_start = i + 1;
            break;
        }

        const char *name = NULL;
        size_t nlen = 0;
        const char *eq_val = NULL;
        if (!split_flag(arg, &name, &nlen, &eq_val)) {
            fallback_exec(argc, argv);
        }

        bool ok = true;
        if (try_parse_common_flag(name, nlen, eq_val, argc, argv, &i, &common, &ok)) {
            if (!ok || common.direct || common.has_config) {
                fallback_exec(argc, argv);
            }
            continue;
        }

        if (is_query) {
            if (name_is(name, nlen, "target")) {
                ok = consume_string_flag(argc, argv, &i, eq_val, &qopts.target);
            } else if (name_is(name, nlen, "ref")) {
                ok = consume_string_flag(argc, argv, &i, eq_val, &qopts.ref);
            } else if (name_is(name, nlen, "mode")) {
                ok = consume_string_flag(argc, argv, &i, eq_val, &qopts.mode);
            } else if (name_is(name, nlen, "vector-mode")) {
                ok = consume_string_flag(argc, argv, &i, eq_val, &qopts.vector_mode);
            } else if (name_is(name, nlen, "operator")) {
                ok = consume_string_flag(argc, argv, &i, eq_val, &qopts.operator_str);
            } else if (name_is(name, nlen, "query-mode")) {
                ok = consume_string_flag(argc, argv, &i, eq_val, &qopts.query_mode);
            } else if (name_is(name, nlen, "fuzzy")) {
                ok = consume_string_flag(argc, argv, &i, eq_val, &qopts.fuzzy);
            } else if (name_is(name, nlen, "top-k")) {
                ok = consume_int_flag(argc, argv, &i, eq_val, &qopts.top_k);
            } else if (name_is(name, nlen, "top-dir")) {
                ok = consume_string_flag(argc, argv, &i, eq_val, &qopts.top_dir);
            } else if (name_is(name, nlen, "ext")) {
                ok = consume_string_flag(argc, argv, &i, eq_val, &qopts.ext);
            } else if (name_is(name, nlen, "lang")) {
                ok = consume_string_flag(argc, argv, &i, eq_val, &qopts.lang);
            } else if (name_is(name, nlen, "kind")) {
                ok = consume_string_flag(argc, argv, &i, eq_val, &qopts.kind);
            } else if (name_is(name, nlen, "defs-only")) {
                ok = consume_bool_flag(eq_val, &qopts.defs_only);
            } else if (name_is(name, nlen, "scope")) {
                ok = consume_string_flag(argc, argv, &i, eq_val, &qopts.scope);
            } else if (name_is(name, nlen, "state")) {
                ok = consume_string_flag(argc, argv, &i, eq_val, &qopts.state);
            } else if (name_is(name, nlen, "exclude-bots")) {
                ok = consume_bool_flag(eq_val, &qopts.exclude_bots);
            } else if (name_is(name, nlen, "slop")) {
                ok = consume_int_flag(argc, argv, &i, eq_val, &qopts.slop);
            } else if (name_is(name, nlen, "collection")) {
                ok = consume_string_flag(argc, argv, &i, eq_val, &qopts.collection);
            } else if (name_is(name, nlen, "response-mode")) {
                ok = consume_string_flag(argc, argv, &i, eq_val, &qopts.response_mode);
            } else if (name_is(name, nlen, "max-passage-runes")) {
                ok = consume_int_flag(argc, argv, &i, eq_val, &qopts.max_passage_runes);
            } else if (name_is(name, nlen, "explain")) {
                ok = consume_bool_flag(eq_val, &qopts.explain);
            } else {
                /* Unknown flag: fall back to treedb-repo-mcp. */
                fallback_exec(argc, argv);
            }
        } else {
            if (name_is(name, nlen, "symbol")) {
                ok = consume_string_flag(argc, argv, &i, eq_val, &gopts.symbol);
            } else if (name_is(name, nlen, "target")) {
                ok = consume_string_flag(argc, argv, &i, eq_val, &gopts.target);
            } else if (name_is(name, nlen, "path")) {
                ok = consume_string_flag(argc, argv, &i, eq_val, &gopts.path);
            } else if (name_is(name, nlen, "ref")) {
                ok = consume_string_flag(argc, argv, &i, eq_val, &gopts.ref);
            } else if (name_is(name, nlen, "mode")) {
                ok = consume_string_flag(argc, argv, &i, eq_val, &gopts.mode);
            } else if (name_is(name, nlen, "depth")) {
                ok = consume_int_flag(argc, argv, &i, eq_val, &gopts.depth);
            } else if (name_is(name, nlen, "top-k")) {
                ok = consume_int_flag(argc, argv, &i, eq_val, &gopts.top_k);
            } else if (name_is(name, nlen, "include-body")) {
                ok = consume_bool_flag(eq_val, &gopts.include_body);
            } else if (name_is(name, nlen, "no-tests")) {
                ok = consume_bool_flag(eq_val, &gopts.no_tests);
            } else {
                /* Unknown flag: fall back to treedb-repo-mcp. */
                fallback_exec(argc, argv);
            }
        }

        if (!ok) {
            fallback_exec(argc, argv);
        }
    }

    if (common.direct || common.has_config) {
        fallback_exec(argc, argv);
    }

    buf_t sock_path;
    buf_init(&sock_path);
    if (!resolve_socket_path(&common, &sock_path) || sock_path.len == 0) {
        buf_free(&sock_path);
        fallback_exec(argc, argv);
    }

    struct sockaddr_un addr;
    memset(&addr, 0, sizeof(addr));
    addr.sun_family = AF_UNIX;
    if (sock_path.len >= sizeof(addr.sun_path)) {
        buf_free(&sock_path);
        fallback_exec(argc, argv);
    }
    memcpy(addr.sun_path, sock_path.data, sock_path.len + 1);
    buf_free(&sock_path);

    /* Build JSON request payload. */
    buf_t body;
    buf_init(&body);
    const char *endpoint = is_query ? "/cli/query" : "/cli/graph";

    if (is_query) {
        buf_t joined;
        buf_init(&joined);
        for (int i = pos_start; i < argc; i++) {
            if (i > pos_start) {
                if (!buf_append_char(&joined, ' ')) {
                    buf_free(&joined);
                    buf_free(&body);
                    fallback_exec(argc, argv);
                }
            }
            if (!buf_append_str(&joined, argv[i])) {
                buf_free(&joined);
                buf_free(&body);
                fallback_exec(argc, argv);
            }
        }
        const char *qtrim = "";
        size_t qlen = 0;
        if (joined.data != NULL) {
            trim_ascii_range(joined.data, joined.len, &qtrim, &qlen);
        }
        bool built = build_query_json(&qopts, qtrim, qlen, &body);
        buf_free(&joined);
        if (!built) {
            buf_free(&body);
            fallback_exec(argc, argv);
        }
    } else {
        const char *raw_sym = gopts.symbol ? gopts.symbol : "";
        const char *sym_trim = "";
        size_t sym_len = 0;
        trim_ascii_range(raw_sym, strlen(raw_sym), &sym_trim, &sym_len);
        if (sym_len == 0 && pos_start < argc) {
            trim_ascii_range(argv[pos_start], strlen(argv[pos_start]), &sym_trim, &sym_len);
        }
        if (!build_graph_json(&gopts, sym_trim, sym_len, &body)) {
            buf_free(&body);
            fallback_exec(argc, argv);
        }
    }

    /* Connect to daemon Unix socket. */
    int fd = socket(AF_UNIX, SOCK_STREAM, 0);
    if (fd < 0) {
        buf_free(&body);
        fallback_exec(argc, argv);
    }

    struct timeval rcv_tv;
    rcv_tv.tv_sec = 60;
    rcv_tv.tv_usec = 0;
    (void)setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &rcv_tv, sizeof(rcv_tv));

    struct timeval snd_tv;
    snd_tv.tv_sec = 10;
    snd_tv.tv_usec = 0;
    (void)setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, &snd_tv, sizeof(snd_tv));

    int rc = 0;
    do {
        rc = connect(fd, (struct sockaddr *)&addr, (socklen_t)sizeof(addr));
    } while (rc < 0 && errno == EINTR);

    if (rc < 0) {
        close(fd);
        buf_free(&body);
        fallback_exec(argc, argv);
    }

    /* Ignore SIGPIPE so a dropped connection returns an error instead of killing us. */
    (void)signal(SIGPIPE, SIG_IGN);

    /* Build HTTP/1.1 request headers + body. */
    buf_t req;
    buf_init(&req);
    char hdr[256];
    int hlen = snprintf(
        hdr, sizeof(hdr),
        "POST %s HTTP/1.1\r\n"
        "Host: localhost\r\n"
        "Content-Type: application/json\r\n"
        "Content-Length: %zu\r\n"
        "Connection: close\r\n"
        "\r\n",
        endpoint, body.len
    );
    if (hlen <= 0 || (size_t)hlen >= sizeof(hdr) ||
        !buf_append(&req, hdr, (size_t)hlen) ||
        !buf_append(&req, body.data, body.len)) {
        close(fd);
        buf_free(&req);
        buf_free(&body);
        fprintf(stderr, "error: out of memory building daemon request\n");
        return 1;
    }
    buf_free(&body);

    if (!write_all(fd, req.data, req.len)) {
        int saved_write_errno = errno;
        close(fd);
        buf_free(&req);
        fprintf(stderr, "error: writing request to daemon: %s\n", strerror(saved_write_errno));
        return 1;
    }
    buf_free(&req);

    /* Read full HTTP response up to MAX_RESPONSE_BYTES. */
    buf_t resp;
    buf_init(&resp);
    char tmp[READ_CHUNK_BYTES];
    bool read_err = false;
    int saved_read_errno = 0;
    for (;;) {
        ssize_t n = read(fd, tmp, sizeof(tmp));
        if (n < 0) {
            if (errno == EINTR) {
                continue;
            }
            read_err = true;
            saved_read_errno = errno;
            break;
        }
        if (n == 0) {
            break;
        }
        if ((size_t)n > MAX_RESPONSE_BYTES - resp.len) {
            close(fd);
            buf_free(&resp);
            fprintf(stderr, "error: daemon response exceeded %u bytes\n", MAX_RESPONSE_BYTES);
            return 1;
        }
        if (!buf_append(&resp, tmp, (size_t)n)) {
            close(fd);
            buf_free(&resp);
            fprintf(stderr, "error: out of memory reading daemon response\n");
            return 1;
        }
    }
    close(fd);

    if (read_err) {
        buf_free(&resp);
        fprintf(stderr, "error: reading daemon response: %s\n", strerror(saved_read_errno));
        return 1;
    }

    const char *sep = resp.data ? find_bytes(resp.data, resp.len, "\r\n\r\n", 4) : NULL;
    if (sep == NULL) {
        buf_free(&resp);
        fprintf(stderr, "error: invalid or incomplete response from daemon\n");
        return 1;
    }

    size_t hdr_len = (size_t)(sep - resp.data);
    if (hdr_len < 12 || memcmp(resp.data, "HTTP/1.", 7) != 0) {
        buf_free(&resp);
        fprintf(stderr, "error: invalid or incomplete response from daemon\n");
        return 1;
    }

    /* Parse HTTP status code after first space on status line. */
    const char *sp = (const char *)memchr(resp.data, ' ', hdr_len);
    if (sp == NULL || (size_t)(sp - resp.data) + 4 > hdr_len) {
        buf_free(&resp);
        fprintf(stderr, "error: invalid or incomplete response from daemon\n");
        return 1;
    }
    sp++;
    while (sp < resp.data + hdr_len && *sp == ' ') sp++;
    if ((size_t)(resp.data + hdr_len - sp) < 3 ||
        !isdigit((unsigned char)sp[0]) ||
        !isdigit((unsigned char)sp[1]) ||
        !isdigit((unsigned char)sp[2])) {
        buf_free(&resp);
        fprintf(stderr, "error: invalid or incomplete response from daemon\n");
        return 1;
    }
    int status = (sp[0] - '0') * 100 + (sp[1] - '0') * 10 + (sp[2] - '0');

    const char *resp_body = sep + 4;
    size_t resp_body_len = resp.len - (size_t)(resp_body - resp.data);

    buf_t decoded;
    buf_init(&decoded);
    const char *out_body = resp_body;
    size_t out_len = resp_body_len;

    if (headers_have_chunked(resp.data, hdr_len)) {
        if (!decode_chunked(resp_body, resp_body_len, &decoded)) {
            buf_free(&decoded);
            buf_free(&resp);
            fprintf(stderr, "error: invalid chunked response from daemon\n");
            return 1;
        }
        out_body = decoded.data ? decoded.data : "";
        out_len = decoded.len;
    } else {
        size_t expected_len = 0;
        int cl_res = headers_get_content_length(resp.data, hdr_len, &expected_len);
        if (cl_res < 0) {
            buf_free(&decoded);
            buf_free(&resp);
            fprintf(stderr, "error: invalid Content-Length header from daemon\n");
            return 1;
        }
        if (cl_res > 0 && resp_body_len != expected_len) {
            buf_free(&decoded);
            buf_free(&resp);
            fprintf(stderr, "error: truncated daemon response (got %zu of %zu bytes)\n",
                    resp_body_len, expected_len);
            return 1;
        }
    }

    if (status >= 200 && status < 300) {
        if (out_len > 0) {
            if (!write_all(STDOUT_FILENO, out_body, out_len)) {
                buf_free(&decoded);
                buf_free(&resp);
                return 1;
            }
            if (out_body[out_len - 1] != '\n') {
                (void)write_all(STDOUT_FILENO, "\n", 1);
            }
        }
        buf_free(&decoded);
        buf_free(&resp);
        return 0;
    }

    /* HTTP 4xx/5xx from a live daemon: report error and exit 1 (do NOT fall back). */
    buf_t err_msg;
    buf_init(&err_msg);
    if (extract_json_error(out_body, out_len, &err_msg)) {
        fprintf(stderr, "error: %s\n", err_msg.data);
    } else {
        const char *etrim = "";
        size_t elen = 0;
        trim_ascii_range(out_body, out_len, &etrim, &elen);
        if (elen > 0) {
            fprintf(stderr, "error: daemon %s HTTP %d: %.*s\n", endpoint, status, (int)elen, etrim);
        } else {
            fprintf(stderr, "error: daemon %s HTTP %d\n", endpoint, status);
        }
    }
    buf_free(&err_msg);
    buf_free(&decoded);
    buf_free(&resp);
    return 1;
}
