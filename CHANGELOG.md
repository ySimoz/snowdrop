# Changelog

All notable changes to Snowdrop are documented in this file.

## [v0.2.1] - 2026-12-01

### Performance & Networking
- **4-stream parallel transfers**: Files `>= 4 MiB` split across 4 concurrent HTTP streams (`/v1/transfer/chunk` + `/v1/transfer/commit`) with atomic SHA-256 verification and automatic single-stream fallback for smaller files or legacy peers.
- **Hot-path I/O & HTTP reuse**: Throttled Go progress callbacks to `100ms`, eliminated duplicate batch progress emissions, raised transfer buffers from `64 KB` to `256 KB`, added `bufio` receiver writes, and reused a pooled `http.Client` with keep-alive draining.
- **Direct UDP pre-warming**: Runs `tailcfg.PingDisco` probes in parallel with source hashing (and upon peer discovery) to establish a direct peer-to-peer path before streaming.

### Clients & UI
- **Connection visibility**: Peer rows on macOS (main window + menu bar) and Android display `Direct` or `Relay (<region>)` connection status.
- **Smoothed speed meter**: macOS and Android compute speed across a `1.5s` sliding window instead of short burst deltas.
- **macOS menu bar polish**: Disabled unintended text-selection I-beam cursor, added action hover states, and limited Send hover feedback to enabled targets.
- **Repository cleanup**: Promoted the native clients to `macos/` and `android/` and removed legacy apps, rewrite docs, and `go.work*`.

## [v0.2.0] - 2026-11-27

### Added & Changed
- **macOS (`macos/`)**: Native macOS 26+ SwiftUI client with Liquid Glass UI, menu-bar-first launch (`LSUIElement`), standalone Settings window, Finder Share Extension & Services support, App Sandbox + Hardened Runtime, and actor-isolated Go C-FFI bridge.
- **Android (`android/`)**: Native Jetpack Compose Material 3 client (Light & Dark), Two-Layer Liquid Glass via Haze, 16 KB ELF page-size compliance (`NDK r27`), Android 15 Foreground Service (`onTimeout`), 3-slot approval queue + Trust Circle, atomic MediaStore `IS_PENDING` / SAF storage, and multi-file Share Sheet.
- **Core (`core/`)**: Data-race fixes, `StopAndWait(3s)` clean shutdown, `OnApprovalDismissed` timeout notifications, 0-byte batch support, expired session pruning, and Android FD leak prevention.

[v0.2.1]: https://github.com/ySimoz/snowdrop/compare/v0.2.0...v0.2.1
[v0.2.0]: https://github.com/ySimoz/snowdrop/compare/v0.10.0...v0.2.0
