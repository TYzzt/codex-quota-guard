"""Exercise the compiled C ABI against a fake CPA host; no live credentials or inference."""

import base64
import ctypes as c
import json
import sys


class Buffer(c.Structure):
    _fields_ = [("ptr", c.c_void_p), ("len", c.c_size_t)]


HostCall = c.CFUNCTYPE(c.c_int, c.c_void_p, c.c_char_p, c.c_void_p, c.c_size_t, c.POINTER(Buffer))
Free = c.CFUNCTYPE(None, c.c_void_p, c.c_size_t)
PluginCall = c.CFUNCTYPE(c.c_int, c.c_char_p, c.c_void_p, c.c_size_t, c.POINTER(Buffer))
Shutdown = c.CFUNCTYPE(None)


class HostAPI(c.Structure):
    _fields_ = [("version", c.c_uint32), ("ctx", c.c_void_p), ("call", HostCall), ("free", Free)]


class PluginAPI(c.Structure):
    _fields_ = [("version", c.c_uint32), ("call", PluginCall), ("free", Free), ("shutdown", Shutdown)]


buffers = {}
usage = 95
broken = False
probes = 0


@Free
def free_host(ptr, length):
    buffers.pop(ptr, None)


@HostCall
def host_call(ctx, method, request, length, response):
    global probes
    method = method.decode()
    req = json.loads(c.string_at(request, length))
    if method == "host.auth.list":
        result = {"files": [{"auth_index": "codex", "provider": "codex"}, {"auth_index": "other", "provider": "copilot"}]}
    elif method == "host.auth.get":
        assert req["auth_index"] == "codex"
        result = {"json": {"access_token": "fake-token", "account_id": "fake-account"}}
    elif method == "host.http.operation_open":
        result = {"operation_id": "op"}
    elif method == "host.http.do":
        probes += 1
        assert req["url"] == "https://chatgpt.com/backend-api/wham/usage"
        assert req["headers"]["Authorization"] == ["Bearer fake-token"]
        if broken:
            result = {"StatusCode": 503, "Body": base64.b64encode(b"upstream-secret-must-not-leak").decode()}
        else:
            data = {"rate_limit": {"primary_window": {"used_percent": usage, "limit_window_seconds": 18000, "reset_at": 2100000000}, "secondary_window": {"used_percent": 1, "limit_window_seconds": 604800, "reset_at": 2100000100}}}
            result = {"StatusCode": 200, "Body": base64.b64encode(json.dumps(data).encode()).decode()}
    else:
        raise AssertionError(method)
    payload = json.dumps({"ok": True, "result": result}).encode()
    buf = c.create_string_buffer(payload)
    ptr = c.addressof(buf)
    buffers[ptr] = buf
    response.contents.ptr, response.contents.len = ptr, len(payload)
    return 0


lib = c.CDLL(sys.argv[1])
lib.cliproxy_plugin_init.argtypes = [c.POINTER(HostAPI), c.POINTER(PluginAPI)]
host = HostAPI(1, None, host_call, free_host)
plugin = PluginAPI()
assert lib.cliproxy_plugin_init(c.byref(host), c.byref(plugin)) == 0
assert plugin.version == 1


def call(method, data):
    payload = json.dumps(data).encode()
    buf = c.create_string_buffer(payload)
    response = Buffer()
    code = plugin.call(method.encode(), buf, len(payload), c.byref(response))
    assert code == 0
    try:
        env = json.loads(c.string_at(response.ptr, response.len))
    finally:
        plugin.free(response.ptr, response.len)
    assert env["ok"], env
    return env["result"]


registration = call("plugin.register", {})
assert registration["capabilities"]["request_interceptor_omit_body_after"]
routes = call("management.register", {"BasePath": "/v0/management"})
assert routes["routes"][0]["Path"] == "/v0/management/plugins/codex-quota-guard/status"
req = {"ToFormat": "codex", "Metadata": {"selected_auth_index": "codex"}, "host_callback_id": "callback"}
resp = call("request.intercept_after", req)
assert resp["Terminate"] and resp["TerminateScope"] == "credential" and resp["StatusCode"] == 429
assert call("request.intercept_after", req)["StatusCode"] == 429 and probes == 1

# A hot threshold update changes the result without replacing account credentials.
cfg = base64.b64encode(b"five_hour_used_percent: 99\nweekly_used_percent: 99\n").decode()
call("plugin.reconfigure", {"config_yaml": cfg})
assert not call("request.intercept_after", req).get("Terminate")
assert not call("request.intercept_after", {"ToFormat": "codex", "Metadata": {"selected_auth_index": "other"}}).get("Terminate")

# Force a failed probe and verify a credential-scoped 503, then restore quota.
broken = True
status_req = {"Method": "GET", "Path": "/status", "Query": {"refresh": ["1"]}, "host_callback_id": "callback"}
call("management.handle", status_req)
resp = call("request.intercept_after", req)
assert resp["Terminate"] and resp["StatusCode"] == 503
assert "secret" not in base64.b64decode(resp["ResponseBody"]).decode()
broken, usage = False, 0
call("management.handle", status_req)
assert not call("request.intercept_after", req).get("Terminate")
assert not buffers, "host callback buffers were leaked"
plugin.shutdown()
print("C ABI smoke passed: registration, thresholds, caching, hot reload, provider isolation, failure, recovery, buffer ownership")
