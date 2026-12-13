# Codex Quota Guard

A small CLIProxyAPI C ABI plugin that protects the official Codex OAuth five-hour and weekly quotas. Tested with CLIProxyAPI v8.1.18 and v8.1.23. The plugin uses C ABI 1 and RPC schema 12. This is a third-party plugin, not an OpenAI product.

## Behavior

- Pause subsequent requests for a credential when five-hour usage reaches **95%** or weekly usage reaches **98%**. Both thresholds are configurable in CPAMC's plugin settings.
- Return a **credential-scoped** rejection, allowing CPA to try another eligible credential. If none remain, the client receives HTTP 429.
- Check after credential selection, including sticky sessions. In-progress model generations are not interrupted.
- Query only `https://chatgpt.com/backend-api/wham/usage`, through the CPA host HTTP bridge. OAuth tokens stay in server memory and are neither stored by the plugin nor returned in status/error responses.
- Cache quota probes for **15 seconds** per account and serialize concurrent probes. A reset invalidates the cached snapshot; a new successful probe restores access automatically when usage is below both thresholds.
- Fail closed for the selected Codex OAuth credential when quota cannot be verified: HTTP 503, with other eligible credentials still tried. Retry after the configured refresh interval.
- Other providers and runtime-only/API-key credentials are excluded. The plugin does not edit auth files, disable accounts, or replace CPA's scheduler.

**Limits:** Upstream quota reporting and cache updates have delay. Concurrent requests already admitted, long-running generations, and usage outside CPA can cross a threshold. This is an admission guard, not an exact consumption cap. It protects the main official quota windows, not separate model-specific/additional limits. Plugin disabling, unloading, or host-level plugin failure removes protection; check that the plugin is loaded. Network routing follows the host HTTP bridge; credential-specific proxy overrides are not resolved by this plugin.

## Install

Releases cover amd64 and arm64 on Linux, macOS, and Windows. Linux builds target Debian 12 / glibc 2.36 or newer. For Alpine/musl, build in a matching environment.

1. Download `codex-quota-guard_<version>_<os>_<arch>.zip` and `checksums.txt` from this repository's Releases page. Choose `linux`, `darwin` (macOS), or `windows` and the architecture of the CPA process. Verify the archive SHA-256 against the manifest using `sha256sum` (Linux), `shasum -a 256` (macOS), or `Get-FileHash -Algorithm SHA256` (PowerShell).
2. Extract the library into CPA's configured plugin directory. Keep its original name (`codex-quota-guard.so`, `codex-quota-guard.dylib`, or `codex-quota-guard.dll`).
3. Merge [config.example.yaml](config.example.yaml) into the existing CPA configuration; preserve other plugins and settings.
4. Reload the configuration, or restart CPA if required by the installed version. Confirm this plugin is listed and enabled in CPAMC.

```yaml
plugins:
  enabled: true
  dir: "/CLIProxyAPI/plugins"
  configs:
    codex-quota-guard:
      enabled: true
      five_hour_used_percent: 95
      weekly_used_percent: 98
      refresh_seconds: 15
```

Thresholds must be greater than 0 and at most 100. Refresh interval must be between 1 and 300 seconds. Valid setting changes immediately affect future admission decisions, including cached snapshots.

## Status

The plugin registers an **authenticated management API route**, not a public browser resource:

```text
GET /v0/management/plugins/codex-quota-guard/status
GET /v0/management/plugins/codex-quota-guard/status?refresh=1
```

Authenticate using the CPA management secret. `refresh=1` checks enabled Codex OAuth accounts immediately without an inference request. The response includes account indexes, quota windows, check times, block reasons, and sanitized errors. No OAuth token, email, account JSON, or model request body is returned. `needs_probe` means the next request must refresh quota before admission; status without `refresh=1` only shows cached data.

## Build and verify

```sh
go test -race ./...
go vet ./...
mkdir -p build
go build -buildvcs=false -trimpath -buildmode=c-shared -o build/codex-quota-guard.so .
python3 tests/abi_smoke.py build/codex-quota-guard.so
```

Go 1.24+, a matching C compiler, and Python 3 for the ABI smoke test are required. The only Go dependency is `gopkg.in/yaml.v3`; minimal ABI payload types are defined locally rather than importing the entire CPA server. CI uses Go 1.26.10 with Debian Bookworm on Linux, native macOS runners, and LLVM-MinGW for Windows. It runs the ABI smoke test on Linux and macOS and checks the exported entry point on Windows. Version tags matching the plugin version publish six single-library ZIPs and `checksums.txt`.

To remove the plugin, disable `plugins.configs.codex-quota-guard.enabled` and reload CPA. After the host unloads it, the library may be removed. No credential-file cleanup is needed.

## Provenance

The C ABI bindings follow CPA's public plugin examples and interface at commit `4b6f627` (v8.1.18). Tests cover thresholds, window identity, invalid responses, probe caching, failure/recovery, hot settings, provider isolation, and the compiled native ABI. Keep compatibility validation in place when upgrading CPA.
