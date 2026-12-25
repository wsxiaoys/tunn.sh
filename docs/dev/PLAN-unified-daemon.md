# PLAN — Unified Local Daemon (`tunn _daemon`) & Signal Uplink Reuse

**Status:** In progress (Phase 1)  
**One-liner:** Consolidate `tunn _daemon` (node) and `tunn _up` (device + `127.0.0.1:22879`) into one local daemon with independent `Node` / `Device` / `Control Plane` subsystems, unified `prefs.json`, a `0600` control socket (`daemon.sock`), and `signal` multiplexing over the node's existing yamux uplink.

---

## Why

Today a machine running both a node (`tunn connect`) and the local device panel/proxy (`tunn up`) runs two OS services (`tunn` + `tunn-up`), two processes (`tunn _daemon` + `tunn _up`), two log files (`daemon.log` + `up.log`), two state files (`daemon.json` + `up.json`), two persistent SSH connections to the relay (node uplink + `_signal`), and split configuration (`prefs.json` vs service unit argv).

As a result:
- Pure-node machines have no `22879` WebUI to inspect node status/logs or adjust node settings.
- The `#node` tab in WebUI is read-only and has no live node log stream.
- Running both roles doubles persistent SSH connections to the relay.

## Scope & Design

### 1. Single Daemon, Pluggable Subsystems
One OS service (`tunn` / `sh.tunn.client` / `tunn-node`) running `tunn _daemon`, hosting:
- **Control Plane**:
  - `$TUNN_STATE/daemon.sock` (`0600`, HTTP-over-Unix-Socket): full-privilege CLI control channel (`connect`/`disconnect`/`up`/`down`/`status`/`logs`).
  - `127.0.0.1:22879` (optional `--no-panel`): browser WebUI, `/proxy.pac`, and CSRF/Host-guarded LocalAPI (safe mutations only; e.g. `shell` restricted to known muxer/login shell allowlist).
  - Unified rotating `$TUNN_STATE/daemon.log` + in-memory `logRing` tagged with `source=node|device|panel`.
- **Node Subsystem** (`prefs.node.enabled`): reverse SSH + yamux uplink, `sshd`, muxer, direct UDP/QUIC, mDNS, peer-relay, exit server. Independent `context.Context` for in-process start/stop/reload without dropping Device proxy or PAC.
- **Device Subsystem** (`prefs.device.enabled`): `127.0.0.1:22880` Mixed proxy (`webproxy` + `exit`), OS PAC (`sysproxy`, keeping `web-pac.json` intact for cross-version restore).
- **Built-in `SignalMux`** (daemon-level infrastructure listening on existing `signal-<identity-hash>.sock`):
  - Active whenever `device.enabled == true` OR (Node is connected and `welcome.signal_stream == true`).
  - Upstream selection: prefer Node's existing yamux uplink (`OpenStream` with `{"kind":"signal"}` on demand) when Node is connected and non-restricted; otherwise fall back to standalone `ssh -T <relay> signal` when `device.enabled == true`.
  - When daemon is not running (or neither condition holds), `tunn dial` keeps its existing on-demand `tunn _signal` (4 h idle) fallback unchanged.

### 2. Unified Configuration (`$TUNN_DATA/prefs.json`)
Single top-level `relay` (default `"tunn.sh"`) and `panel_port` (default `22879`), existing setup/web preferences, plus `node` and `device` blocks:
- `relay`: shared relay host[:port] for both Node and Device.
- `panel_port`: local Control Plane HTTP port (default `22879`).
- `node`: `enabled`, `shell`, `peer_relay`, `mdns`, `direct_port`.
- `device`: `enabled`.

### 3. Clean Break (No Backward Compatibility Shims)
- Remove separate `tunn-up` / `sh.tunn.up` OS service, `tunn _up` subcommand, `up.json`, and `up.log` (keep `web-pac.json` for PAC restore).
- `tunn connect` and `tunn up` share an idempotent `ensureDaemon()` installer — whichever runs first installs the single OS service; `tunn disconnect` and `tunn down` uninstall it once both roles are disabled.
- Windows `--system` (`S4U + BootTrigger`) runs without an interactive desktop session; `device`/PAC stays scoped to interactive user sessions (`--session` / default non-elevated).

---

## Phases

### Phase 1 — Signal over Node yamux uplink & Unified `prefs.json`
- Extend `internal/proto` (`Welcome.SignalStream`, `StreamSignal = "signal"`).
- Extract `Server.ServeSignalStream` in `internal/server/signal.go` and wire `internal/mesh` to accept client-initiated `{"kind":"signal"}` yamux streams for non-restricted nodes.
- Expose live uplink signal stream opener in `internal/node`.
- Extend `internal/prefs` with top-level `Relay`, `Node`, and `Device` config blocks.

### Phase 2 — Unified `tunn _daemon`, `daemon.sock`, & Subsystem Lifecycle
- Consolidate `tunn _daemon` and `tunn _up` into one supervisor process with Control Plane (`daemon.sock` + `22879`), Node Subsystem, Device Subsystem, and `SignalMux`.
- Switch `connect`/`disconnect`/`up`/`down`/`status`/`logs` to talk over `daemon.sock` with shared `ensureDaemon()`.
- Unify logging into `daemon.log` + tagged `logRing` (`source=node|device|panel`).
- Clean break: remove `tunn _up`, `tunn-up` service, `up.json`, `up.log`.

### Phase 3 — WebUI `#node` Configuration & Dual-Source Logs
- Expose `/v1/node/config`, `/v1/node/start|stop|reload`, `/v1/device/start|stop`, and `/v1/logs?source=all|node|device`.
- Upgrade `#node` tab with live node logs, start/stop/restart controls, and safe node settings (allowlisted shell/muxer picker, `ssh_config`, `skill`, `auto_update`, `ssh_443`, `peer_relay`, `mdns`, `direct_port`).
- Smart default tab selection when only one subsystem is enabled; remove this plan doc once shipped.

---

## Decisions
- **Single `relay` in `prefs.json`:** Node and Device share one top-level `relay`; multi-relay isolation uses separate `TUNN_DATA`/`TUNN_STATE` dirs.
- **Control socket + 22879:** CLI talks exclusively over `0600` `$TUNN_STATE/daemon.sock` (OS user-isolated, independent of `--no-panel` or panel port); Browser talks to `127.0.0.1:22879` with CSRF/Host checks and restricted write scope.
- **`SignalMux` ownership:** Owned by Daemon, not tied solely to Device — rides Node's yamux uplink for free when available, falls back to standalone `ssh -T signal` when Device is active without a usable Node uplink.
