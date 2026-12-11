package main

/*
#include <stdint.h>
#include <stdlib.h>

typedef struct { void* ptr; size_t len; } cliproxy_buffer;
typedef int (*host_call_fn)(void*, const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*free_fn)(void*, size_t);
typedef struct {
    uint32_t abi_version;
    void* host_ctx;
    host_call_fn call;
    free_fn free_buffer;
} cliproxy_host_api;
typedef int (*plugin_call_fn)(char*, uint8_t*, size_t, cliproxy_buffer*);
typedef void (*shutdown_fn)(void);
typedef struct {
    uint32_t abi_version;
    plugin_call_fn call;
    free_fn free_buffer;
    shutdown_fn shutdown;
} cliproxy_plugin_api;

extern int quotaPluginCall(char*, uint8_t*, size_t, cliproxy_buffer*);
extern void quotaPluginFree(void*, size_t);
extern void quotaPluginShutdown(void);

static cliproxy_host_api stored_host;
static void store_host(const cliproxy_host_api* host) { stored_host = *host; }
static int call_host(const char* method, const uint8_t* req, size_t len, cliproxy_buffer* out) {
    if (stored_host.call == NULL) return 1;
    return stored_host.call(stored_host.host_ctx, method, req, len, out);
}
static void free_host(void* ptr, size_t len) {
    if (ptr != NULL && stored_host.free_buffer != NULL) stored_host.free_buffer(ptr, len);
}
*/
import "C"

import (
	"encoding/json"
	"errors"
	"unsafe"
)

var app = newGuard(callHost)

func main() {}

//export cliproxy_plugin_init
func cliproxy_plugin_init(host *C.cliproxy_host_api, plugin *C.cliproxy_plugin_api) C.int {
	if host == nil || plugin == nil || host.abi_version != 1 {
		return 1
	}
	C.store_host(host)
	plugin.abi_version = 1
	plugin.call = C.plugin_call_fn(C.quotaPluginCall)
	plugin.free_buffer = C.free_fn(C.quotaPluginFree)
	plugin.shutdown = C.shutdown_fn(C.quotaPluginShutdown)
	return 0
}

type envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

//export quotaPluginCall
func quotaPluginCall(method *C.char, request *C.uint8_t, length C.size_t, response *C.cliproxy_buffer) (result C.int) {
	if response == nil {
		return 1
	}
	response.ptr, response.len = nil, 0
	defer func() {
		if recover() != nil {
			writeResponse(response, envelope{Error: &rpcError{Code: "plugin_error", Message: "quota guard internal error"}})
			result = 1
		}
	}()
	if method == nil || uint64(length) > 4*1024*1024 {
		writeResponse(response, envelope{Error: &rpcError{Code: "invalid_request", Message: "invalid plugin request"}})
		return 1
	}
	var raw []byte
	if request != nil && length > 0 {
		raw = C.GoBytes(unsafe.Pointer(request), C.int(length))
	}
	value, err := app.handle(C.GoString(method), raw)
	if err != nil {
		writeResponse(response, envelope{Error: &rpcError{Code: "plugin_error", Message: err.Error()}})
		return 0
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return 1
	}
	writeResponse(response, envelope{OK: true, Result: encoded})
	return 0
}

func writeResponse(response *C.cliproxy_buffer, value envelope) {
	raw, err := json.Marshal(value)
	if err != nil {
		return
	}
	response.ptr = C.CBytes(raw)
	response.len = C.size_t(len(raw))
}

//export quotaPluginFree
func quotaPluginFree(ptr unsafe.Pointer, _ C.size_t) { C.free(ptr) }

//export quotaPluginShutdown
func quotaPluginShutdown() {}

func callHost(method string, request, result any) error {
	raw, err := json.Marshal(request)
	if err != nil {
		return errors.New("could not encode host callback")
	}
	cMethod := C.CString(method)
	defer C.free(unsafe.Pointer(cMethod))
	input := C.CBytes(raw)
	defer C.free(input)
	var response C.cliproxy_buffer
	code := C.call_host(cMethod, (*C.uint8_t)(input), C.size_t(len(raw)), &response)
	if response.ptr == nil {
		return errors.New("empty host callback response")
	}
	defer C.free_host(response.ptr, response.len)
	if uint64(response.len) > 4*1024*1024 {
		return errors.New("host callback response is too large")
	}
	data := C.GoBytes(response.ptr, C.int(response.len))
	var env envelope
	if err := json.Unmarshal(data, &env); err != nil || code != 0 || !env.OK {
		// Host errors may include credential details. Do not propagate them.
		return errors.New("host callback failed")
	}
	if result != nil {
		if err := json.Unmarshal(env.Result, result); err != nil {
			return errors.New("invalid host callback result")
		}
	}
	return nil
}
