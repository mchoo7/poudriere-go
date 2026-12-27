#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "bridge.h"
#include "ucl_internal.h"

extern char *pdFetchInclude(char *, int, size_t, size_t *, long long *);

struct remote_budget {
	size_t remaining;
	unsigned requests;
	long long timeout_ns;
};

/* Resolve bare names as if the parser were running in the directory of
 * poudriered.conf. chdir(2) would change the working directory of all Go
 * threads. libucl itself expands $CURDIR and $FILENAME for each include. */
struct file_macro {
	struct ucl_parser *parser;
	const char *dir;
	ucl_macro_handler handler;
	struct remote_budget *budget;
};

/* Both remote configuration and queue/manifest data reject directives
 * before argument parsing. UCL_PARSER_DISABLE_MACRO would ignore them. */
static bool
parse_data(struct ucl_parser *p, const unsigned char *data, size_t len, bool insert)
{
	struct ucl_macro *macros = p->macroes;
	p->macroes = NULL;
	bool ok = insert ? ucl_parser_insert_chunk(p, data, len) :
	    ucl_parser_add_chunk(p, data, len);
	p->macroes = macros;
	return ok;
}

static bool
insert_remote(struct ucl_parser *p, const unsigned char *data, size_t len,
    unsigned priority, enum ucl_duplicate_strategy strategy)
{
	/* insert_chunk inherits the enclosing priority and duplicate policy.
	 * Scope our overrides to this one document. Let libucl manage the
	 * parser state, chunk lifetime and include nesting count. */
	struct ucl_chunk *parent = p->chunks;
	unsigned saved_priority = parent->priority;
	enum ucl_duplicate_strategy saved_strategy = parent->strategy;
	parent->priority = priority;
	parent->strategy = strategy;
	bool ok = parse_data(p, data, len, true);
	if (p->chunks == parent) {
		parent->priority = saved_priority;
		parent->strategy = saved_strategy;
	}
	return ok;
}

/* Leave tokenization, variable expansion and duplicate handling to the
 * same libucl parser. Remote content cannot open a file or fetch another
 * document. Signed includes must never silently fall back to unsigned. */
static bool
remote_include(struct file_macro *m, const unsigned char *name, size_t len,
    const ucl_object_t *args, bool optional)
{
	struct ucl_parser *p = m->parser;
	const ucl_object_t *opt;
	enum ucl_duplicate_strategy strategy = UCL_DUPLICATE_APPEND;
	unsigned priority = 0;
	size_t size = 0;

	if (!ucl_object_toboolean(ucl_object_lookup(args, "url")) ||
	    m->handler == ucl_includes_handler ||
	    ucl_object_toboolean(ucl_object_lookup(args, "sign")) ||
	    ++m->budget->requests > 16)
		return false;
	opt = ucl_object_lookup(args, "try");
	if (opt != NULL)
		optional = ucl_object_toboolean(opt);
	opt = ucl_object_lookup(args, "priority");
	if (opt != NULL)
		priority = ucl_object_toint(opt);
	const char *duplicate = ucl_object_tostring(ucl_object_lookup(args, "duplicate"));
	if (duplicate != NULL) {
		if (!strcmp(duplicate, "merge"))
			strategy = UCL_DUPLICATE_MERGE;
		else if (!strcmp(duplicate, "rewrite"))
			strategy = UCL_DUPLICATE_REWRITE;
		else if (!strcmp(duplicate, "error"))
			strategy = UCL_DUPLICATE_ERROR;
	}
	char *buf = pdFetchInclude((char *)name, len, m->budget->remaining, &size,
	    &m->budget->timeout_ns);
	if (buf == NULL)
		return optional;
	m->budget->remaining -= size;
	bool ok = insert_remote(p, (unsigned char *)buf, size, priority, strategy);
	free(buf);
	return ok;
}

/* Only mutate a private copy of the macro arguments. libucl retains the
 * search directories for subsequent includes in the same configuration. */
static bool
resolve_dirs(ucl_object_t *options, const char *dir)
{
	ucl_object_t *paths = __DECONST(ucl_object_t *, ucl_object_lookup(options, "path"));
	for (unsigned i = 0; i < ucl_array_size(paths); i++) {
		const char *entry = ucl_object_tostring(ucl_array_find_index(paths, i));
		if (entry == NULL || *entry == '/')
			continue;
		char path[PATH_MAX];
		int n = snprintf(path, sizeof(path), "%s/%s", dir, entry);
		if (n < 0 || (size_t)n >= sizeof(path))
			return false;
		ucl_object_t *replacement = ucl_object_fromstring(path);
		if (replacement == NULL)
			return false;
		ucl_object_unref(ucl_array_replace_index(paths, replacement, i));
	}
	return true;
}

static bool
file_macro(const unsigned char *name, size_t len, const ucl_object_t *args,
    void *ud)
{
	struct file_macro *m = ud;
	unsigned char path[PATH_MAX];
	bool load = m->handler == ucl_load_handler;
	bool optional = m->handler == ucl_try_include_handler;
	bool search = !load && ucl_object_type(ucl_object_lookup(args, "path")) == UCL_ARRAY;

	if (len == 0 || len >= sizeof(path))
		return false;
	if (memmem(name, len, "://", 3) != NULL)
		return !load && remote_include(m, name, len, args, optional);
	if (*name != '/' && (load || (!search && m->parser->includepaths == NULL))) {
		int n = snprintf((char *)path, sizeof(path), "%s/%.*s",
		    m->dir, (int)len, name);
		if (n < 0 || (size_t)n >= sizeof(path))
			return false;
		name = path;
		len = n;
	}

	if (!optional && !search)
		return m->handler(name, len, args, m->parser);

	/* This revision's .try_include fails for an absent file. Use
	 * .include(try=true), keeping the other options intact. */
	ucl_object_t *options = args ? ucl_object_copy(args) :
	    ucl_object_typed_new(UCL_OBJECT);
	if (options == NULL)
		return false;
	if (optional)
		ucl_object_replace_key(options, ucl_object_frombool(true), "try", 0, true);
	ucl_macro_handler handler = optional ? ucl_include_handler : m->handler;
	bool ok = (!search || resolve_dirs(options, m->dir)) &&
	    handler(name, len, options, m->parser);
	ucl_object_unref(options);
	return ok;
}

struct output {
	struct pd_result result;
	size_t capacity;
};

static bool
fail(struct output *out, const char *message)
{
	snprintf(out->result.error, sizeof(out->result.error), "%s", message);
	return false;
}

static bool
append(struct output *out, const char *data, size_t len)
{
	struct pd_result *r = &out->result;
	if (len > PD_DOCUMENT_LIMIT - r->len)
		return fail(out, "expanded document too large");
	if (r->len + len > out->capacity) {
		size_t cap = out->capacity ? out->capacity : 256;
		while (cap < r->len + len)
			cap *= 2;
		char *buf = realloc(r->json, cap);
		if (buf == NULL)
			return fail(out, "cannot allocate JSON buffer");
		r->json = buf;
		out->capacity = cap;
	}
	memcpy(r->json + r->len, data, len);
	r->len += len;
	return true;
}

static bool
scalar(struct output *out, const ucl_object_t *value)
{
	size_t len;
	unsigned char *data = ucl_object_emit_len(value, UCL_EMIT_JSON_COMPACT, &len);
	if (data == NULL)
		return fail(out, "cannot serialize UCL value");
	bool ok = append(out, (const char *)data, len);
	free(data);
	return ok;
}

/* Legacy pkg options and numeric version identifiers are strings. */
static bool
manifest_value(struct output *out, const ucl_object_t *value)
{
	char number[64];
	const char *s;
	switch (ucl_object_type(value)) {
	case UCL_NULL:
	case UCL_STRING:
		return scalar(out, value);
	case UCL_BOOLEAN:
		s = ucl_object_toboolean(value) ? "on" : "off";
		break;
	case UCL_FLOAT:
		snprintf(number, sizeof(number), "%.15g", ucl_object_todouble(value));
		if (strpbrk(number, ".eE") == NULL)
			strcat(number, ".0");
		s = number;
		break;
	default:
		s = ucl_object_tostring_forced(value);
		break;
	}
	ucl_object_t *str = s ? ucl_object_fromstring(s) : NULL;
	if (str == NULL)
		return fail(out, "invalid manifest value");
	bool ok = scalar(out, str);
	ucl_object_unref(str);
	return ok;
}

/* libucl's normal JSON emitter merges repeated keys into arrays. Keep
 * distinct fields so the daemon can tell repeated rules from user lists. */
static bool
emit(struct output *out, const ucl_object_t *value, unsigned depth, bool manifest)
{
	const ucl_object_t *head, *item;
	bool first = true;
	bool map = ucl_object_type(value) == UCL_OBJECT;

	if (depth > 64)
		return fail(out, "UCL nesting limit exceeded");
	if (!map && ucl_object_type(value) != UCL_ARRAY)
		return manifest ? manifest_value(out, value) : scalar(out, value);
	if (!append(out, map ? "{" : "[", 1))
		return false;
	ucl_object_iter_t iter = ucl_object_iterate_new(value);
	if (iter == NULL)
		return fail(out, "cannot allocate UCL iterator");
	while ((head = ucl_object_iterate_full(iter, UCL_ITERATE_EXPLICIT)) != NULL) {
		/* UCL_DUPLICATE_ERROR leaks the rejected entry in this revision.
		 * Reject duplicates after the parser takes ownership instead. */
		if (manifest && map && head->next) {
			fail(out, "duplicate manifest key");
			goto done;
		}
		for (item = head; item != NULL; item = map ? item->next : NULL) {
			if (!first && !append(out, ",", 1))
				goto done;
			first = false;
			if (map) {
				size_t len;
				const char *key = ucl_object_keyl(item, &len);
				ucl_object_t *name = ucl_object_fromlstring(key, len);
				if (name == NULL) {
					fail(out, "cannot serialize UCL key");
					goto done;
				}
				bool ok = scalar(out, name);
				ucl_object_unref(name);
				if (!ok || !append(out, ":", 1))
					goto done;
			}
			if (!emit(out, item, depth + 1, manifest))
				goto done;
		}
	}
	append(out, map ? "}" : "]", 1);
done:
	ucl_object_iterate_free(iter);
	return out->result.error[0] == '\0';
}

static const char *
skip_layout(const char *s)
{
	for (;;) {
		s += strspn(s, " \t\r\n");
		if (*s == '#')
			s += strcspn(s, "\n");
		else if (strncmp(s, "/*", 2) == 0) {
			s = strstr(s + 2, "*/");
			if (s == NULL)
				return NULL;
			s += 2;
		} else
			return s;
	}
}

/* libucl permits implicit root objects and may stop at the first closing
 * brace. Reject partially parsed policy and incomplete directives. */
static bool
complete(struct output *out, struct ucl_parser *parser, const char *first)
{
	if (parser->state == UCL_STATE_MACRO_NAME || parser->state == UCL_STATE_MACRO)
		return fail(out, "incomplete directive");
	if (parser->stack && (parser->stack->next || *first == '{' || *first == '['))
		return fail(out, "unterminated configuration block");
	if (!parser->stack && *first != '\0') {
		const char *end = (const char *)parser->chunks->pos;
		if (!((*first == '{' && *end == '}') || (*first == '[' && *end == ']')))
			return fail(out, "invalid configuration block");
		end = skip_layout(end + 1);
		if (end && *end == ';')
			end = skip_layout(end + 1);
		if (!end || *end != '\0')
			return fail(out, "unexpected trailing data");
	}
	return true;
}

struct pd_result
pd_parse(char *input, size_t len, enum pd_mode mode, const char *path, const char *dir)
{
	struct output out = {0};
	bool local = mode == PD_CONFIG;
	bool manifest = mode == PD_MANIFEST;
	const char *first = skip_layout(input);
	if (first == NULL) {
		fail(&out, "unterminated configuration comment");
		return out.result;
	}
	/* Keep line numbers when a comment precedes an explicit root. */
	if (*first == '{' || *first == '[') {
		for (char *p = input; p < first; p++)
			if (*p != '\n')
				*p = ' ';
	}

	struct ucl_parser *parser = ucl_parser_new(local ? UCL_PARSER_KEY_LOWERCASE :
	    UCL_PARSER_NO_FILEVARS | UCL_PARSER_NO_TIME);
	if (parser == NULL) {
		fail(&out, "cannot allocate UCL parser");
		return out.result;
	}
	struct file_macro handlers[4];
	struct remote_budget budget = {PD_DOCUMENT_LIMIT, 0, 10000000000LL};
	if (local) {
		parser->cur_file = realpath(path, NULL);
		if (parser->cur_file == NULL ||
		    !ucl_parser_set_filevars(parser, parser->cur_file, false)) {
			fail(&out, "cannot resolve configuration file");
			goto done;
		}
		const char *names[] = {"include", "try_include", "includes", "load"};
		for (size_t i = 0; i < sizeof(names)/sizeof(names[0]); i++) {
			struct ucl_macro *macro;
			HASH_FIND_STR(parser->macroes, names[i], macro);
			if (macro == NULL) {
				fail(&out, "missing libucl file handler");
				goto done;
			}
			handlers[i] = (struct file_macro){parser, dir, macro->h.handler, &budget};
			macro->h.handler = file_macro;
			macro->ud = &handlers[i];
		}
	}

	bool ok = local ? ucl_parser_add_chunk(parser, (unsigned char *)input, len) :
	    parse_data(parser, (unsigned char *)input, len, false);
	if (!ok) {
		const char *message = ucl_parser_get_error(parser);
		fail(&out, message ? message : "invalid configuration");
		goto done;
	}
	if (!complete(&out, parser, first))
		goto done;
	ucl_object_t *config = ucl_parser_get_object(parser);
	if (config == NULL || (ucl_object_type(config) != UCL_OBJECT &&
	    (local || manifest || ucl_object_type(config) != UCL_ARRAY)))
		fail(&out, "invalid document type");
	else
		emit(&out, config, 0, manifest);
	if (config)
		ucl_object_unref(config);
done:
	ucl_parser_free(parser);
	return out.result;
}
