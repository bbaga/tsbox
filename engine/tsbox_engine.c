// tsbox engine: a minimal QuickJS-ng embedding compiled to WebAssembly.
//
// Built without quickjs-libc, so there is no std/os module, no filesystem,
// no timers and no process access. The only ways out of the sandbox are the
// imports below, all implemented by the Go host (tsbox):
//
//   tsbox.host_call(name, payload) -> response length, or -(len+1) on error
//   tsbox.host_take(dst)           -> copies the pending response into dst
//   tsbox.log(msg)                 -> console output
//   tsbox.interrupt()              -> non-zero to abort the running script
//
// The host drives it through the exported tsbox_* functions:
//   tsbox_init(memory_limit, stack_limit)
//   tsbox_eval(code, len)  -> 0 ok / 1 error; read tsbox_result_ptr/len
//
// A script's completion value may be a promise; tsbox_eval runs the job
// queue to completion and reports the settled value (as a string).

#include <stdint.h>
#include <stdlib.h>
#include <string.h>

#include "quickjs.h"

#define IMPORT(name) __attribute__((import_module("tsbox"), import_name(name)))
#define EXPORT(name) __attribute__((export_name(name)))

IMPORT("host_call") int32_t host_call(const char *name, uint32_t name_len, const char *payload, uint32_t payload_len);
IMPORT("host_take") void host_take(char *dst);
IMPORT("log") void host_log(const char *msg, uint32_t len);
IMPORT("interrupt") int32_t host_interrupt(void);

static JSRuntime *rt;
static JSContext *ctx;
static char *result;
static size_t result_len;

EXPORT("tsbox_alloc") void *tsbox_alloc(uint32_t size) { return malloc(size ? size : 1); }
EXPORT("tsbox_free") void tsbox_free(void *p) { free(p); }
EXPORT("tsbox_result_ptr") const char *tsbox_result_ptr(void) { return result; }
EXPORT("tsbox_result_len") uint32_t tsbox_result_len(void) { return (uint32_t)result_len; }

static void set_result(const char *s, size_t len) {
    free(result);
    result = malloc(len + 1);
    if (!result) {
        result_len = 0;
        return;
    }
    memcpy(result, s, len);
    result[len] = 0;
    result_len = len;
}

// set_result_value stores String(v), or "message\nstack" for Error objects.
static void set_result_value(JSValueConst v) {
    size_t len;
    const char *s = JS_ToCStringLen2(ctx, &len, v, false);
    if (!s) {
        JSValue ex = JS_GetException(ctx); // e.g. out of memory while converting
        JS_FreeValue(ctx, ex);
        set_result("<unprintable value>", 19);
        return;
    }
    if (JS_IsError(v)) {
        JSValue stack = JS_GetPropertyStr(ctx, v, "stack");
        size_t slen = 0;
        const char *st = JS_IsString(stack) ? JS_ToCStringLen2(ctx, &slen, stack, false) : NULL;
        if (st && slen > 0) {
            char *buf = malloc(len + 1 + slen);
            if (buf) {
                memcpy(buf, s, len);
                buf[len] = '\n';
                memcpy(buf + len + 1, st, slen);
                set_result(buf, len + 1 + slen);
                free(buf);
                JS_FreeCString(ctx, st);
                JS_FreeValue(ctx, stack);
                JS_FreeCString(ctx, s);
                return;
            }
        }
        if (st) JS_FreeCString(ctx, st);
        JS_FreeValue(ctx, stack);
    }
    set_result(s, len);
    JS_FreeCString(ctx, s);
}

static int32_t fail_with_exception(void) {
    JSValue ex = JS_GetException(ctx);
    set_result_value(ex);
    JS_FreeValue(ctx, ex);
    return 1;
}

static int interrupt_handler(JSContext *c, void *opaque) {
    (void)c;
    (void)opaque;
    return host_interrupt();
}

// __host(name: string, payload: string): string; throws Error(message) on host error.
static JSValue js_host(JSContext *c, JSValueConst this_val, int argc, JSValueConst *argv) {
    (void)this_val;
    if (argc != 2) return JS_ThrowTypeError(c, "bad host call");
    size_t nlen, plen;
    const char *name = JS_ToCStringLen2(c, &nlen, argv[0], false);
    if (!name) return JS_EXCEPTION;
    const char *payload = JS_ToCStringLen2(c, &plen, argv[1], false);
    if (!payload) {
        JS_FreeCString(c, name);
        return JS_EXCEPTION;
    }
    int32_t r = host_call(name, (uint32_t)nlen, payload, (uint32_t)plen);
    JS_FreeCString(c, name);
    JS_FreeCString(c, payload);

    int is_err = r < 0;
    size_t len = is_err ? (size_t)(-(r + 1)) : (size_t)r;
    char *buf = malloc(len + 1);
    if (!buf) return JS_ThrowOutOfMemory(c);
    host_take(buf);
    buf[len] = 0;
    JSValue out = is_err ? JS_ThrowPlainError(c, "%s", buf) : JS_NewStringLen(c, buf, len);
    free(buf);
    return out;
}

// __log(message: string)
static JSValue js_log(JSContext *c, JSValueConst this_val, int argc, JSValueConst *argv) {
    (void)this_val;
    if (argc < 1) return JS_UNDEFINED;
    size_t len;
    const char *s = JS_ToCStringLen2(c, &len, argv[0], false);
    if (!s) return JS_EXCEPTION;
    host_log(s, (uint32_t)len);
    JS_FreeCString(c, s);
    return JS_UNDEFINED;
}

EXPORT("tsbox_init") int32_t tsbox_init(uint32_t memory_limit, uint32_t stack_limit) {
    rt = JS_NewRuntime();
    if (!rt) return -1;
    if (memory_limit) JS_SetMemoryLimit(rt, memory_limit);
    if (stack_limit) JS_SetMaxStackSize(rt, stack_limit);
    JS_SetInterruptHandler(rt, interrupt_handler, NULL);
    ctx = JS_NewContext(rt);
    if (!ctx) return -2;
    JSValue global = JS_GetGlobalObject(ctx);
    JS_SetPropertyStr(ctx, global, "__host", JS_NewCFunction(ctx, js_host, "__host", 2));
    JS_SetPropertyStr(ctx, global, "__log", JS_NewCFunction(ctx, js_log, "__log", 1));
    JS_FreeValue(ctx, global);
    return 0;
}

// tsbox_eval evaluates code (NUL-terminated, len excludes the NUL) as a
// classic script, then drains the job queue. If the completion value is a
// promise, its settled value is the result.
EXPORT("tsbox_eval") int32_t tsbox_eval(const char *code, uint32_t len) {
    JSValue v = JS_Eval(ctx, code, len, "script.js", JS_EVAL_TYPE_GLOBAL | JS_EVAL_FLAG_STRICT);
    if (JS_IsException(v)) return fail_with_exception();

    for (;;) {
        JSContext *jctx;
        int r = JS_ExecutePendingJob(rt, &jctx);
        if (r == 0) break;
        if (r < 0) {
            JS_FreeValue(ctx, v);
            return fail_with_exception();
        }
    }

    int32_t status = 0;
    JSPromiseStateEnum st = JS_PromiseState(ctx, v);
    if ((int)st < 0) { // not a promise
        set_result_value(v);
    } else if (st == JS_PROMISE_FULFILLED) {
        JSValue r = JS_PromiseResult(ctx, v);
        set_result_value(r);
        JS_FreeValue(ctx, r);
    } else if (st == JS_PROMISE_REJECTED) {
        JSValue r = JS_PromiseResult(ctx, v);
        set_result_value(r);
        JS_FreeValue(ctx, r);
        status = 1;
    } else {
        set_result("script did not complete: a promise never settled", 48);
        status = 1;
    }
    JS_FreeValue(ctx, v);
    return status;
}
