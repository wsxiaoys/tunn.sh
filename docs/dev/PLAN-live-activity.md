# PLAN — Live Activity & Dynamic Island (iOS) + Live Status (Android)

**Status:** Implemented  
**One-liner:** Add an opt-in, privacy-preserving iOS Dynamic Island & Lock Screen Live Activity (and Android ongoing Live Status notification via FCM) that shows room-level aggregate coding-agent counts (`working` / `blocked` / `error` / `done`) with zero text, node names, paths, commands, or terminal snippets.

---

## 1. Why

Paired iOS users already receive E2EE push alerts (`NotificationServiceExtension`) when an agent becomes `blocked` or `error`, but there is no ambient glanceable surface on the Lock Screen or Dynamic Island showing whether agents are still running, how many need attention, or when everything has finished — without unlocking the phone and opening the app.

---

## 2. Hard Privacy & Platform Constraints

- **APNs `liveactivity` bypasses NSE:** Apple's `apns-push-type: liveactivity` pushes deliver `content-state` directly to ActivityKit and never invoke `NotificationServiceExtension`. The `content-state` payload is **plaintext to both the relay and Apple APNs** (TLS in transit, not E2EE).
- **Strict desensitized counts only:** Live Activity payloads carry **only** room-level aggregate integers (`working`, `blocked`, `error`, `done`). They **never** include node names, project names, directories, commands, prompts, tab titles, or terminal snippets.
- **Explicit opt-in:** Disabled by default. Enabling requires an explicit toggle in the iOS app with clear disclosure that aggregate counts (no text) are synced via the relay and APNs.

---

## 3. Aggregation Audit & Architecture Tradeoffs

### Current State
- `internal/node/agents.go`: `agentObserver` seals `[]proto.Agent` into `proto.AgentsBlob` (NaCl `secretbox` + per-recipient `box.SealAnonymous` + Ed25519 signature).
- `internal/mesh/mesh.go` & `internal/mesh/redis_lease.go`: `TypeAgents` stores only opaque `AgentsBlob` under `tunn:node:<key>:agents` (30s lease TTL). The relay currently has zero visibility into agent counts.
- `internal/push/apns.go`: sends `apns-push-type: alert` with `mutable-content: 1` and generic placeholder text so NSE decrypts `AlertEnvelope` on-device.

### Approach Comparison

| Dimension | Approach 1 (Recommended): Node reports optional desensitized counts -> Relay aggregates -> APNs `liveactivity` | Approach 2: Foreground App + NSE piggybacking updates on an existing Activity |
| :--- | :--- | :--- |
| **Background / Lock Screen start** | Supported on iOS 17.2+ (`push-to-start`); iOS 17.0–17.1 falls back to foreground start + background updates | **Not possible** (`Activity.request` requires foreground; NSE cannot start a new Live Activity) |
| **`working` / `All done` accuracy** | Accurate across transitions; stale nodes clear automatically when their 30s lease expires | **Goes permanently stale** (`TypeAlert` only fires on `blocked`/`error`, never when resolved on desktop or when agents finish) |
| **Multi-node room aggregation** | Relay sums counts across all online nodes in the room | NSE sees only a single alert's `Agent`, not the room-wide state |
| **Metadata exposure** | Relay & Apple see room-level integer counts and transition timing (zero text / zero identifiers); disabled unless opted in | None beyond existing alerts |
| **Battery & APNs budget** | Bounded by room-level 2.5s debounce, tuple deduplication, per-token rate limit, `apns-priority: 5` for routine `working` changes, `10` only for `blocked`/`error`/`start`/`end` | No extra APNs pushes, but unsuitable as a reliable lock-screen monitor |

**Recommendation:** Approach 1 (opt-in desensitized counts + relay debounce/rate-limiting).

---

## 4. Proposed Design (Approach 1)

### 4.1 Data Model
- **Wire (`internal/proto`)**: Optional `Counts *AgentCounts` (`Working`, `Blocked`, `Error`, `Done` as `uint8`, each bounded by `MaxAgentsPerNode`) carried alongside `Blob` on `TypeAgents`. Stored in `nodeAgentsRecord` under the existing 30s node lease TTL so offline nodes drop out automatically.
- **ActivityKit (`TunnAgentsAttributes`)**: Shared Swift struct between `Runner` and `TunnLiveActivity` extension with **no** sensitive static attributes (no room ID or node name) and `ContentState { working, blocked, error, done }`.
- **Token registration**: Extend `ssh tunn.sh push` (paired `KindApp` keys only) to register/clear Live Activity `start_token` (iOS 17.2+ `pushToStartTokenUpdates`) and active `update_token` (`activity.pushTokenUpdates`).

### 4.2 APNs Lifecycle (`apns-topic: <bundleID>.push-type.liveactivity`)
1. **Start (`0 -> active`):** When room aggregate `working + blocked + error > 0` and no active `update_token` is registered:
   - iOS 17.2+: relay sends `event: "start"` (`apns-priority: 10`, `stale-date: now + 15m`) to `start_token`; app observes `Activity.activityUpdates` and uploads the newly created activity's `pushTokenUpdates` as `update_token`.
   - iOS 17.0–17.1: app starts the Activity locally in foreground and uploads `update_token`.
2. **Update (`active -> active`):** Relay coalesces room changes with a **2.5s debounce** and deduplicates identical count tuples:
   - New `blocked` or `error` -> `apns-priority: 10` (no `alert` payload, so it never duplicates the E2EE alert banner).
   - `working`-only change -> `apns-priority: 5` (battery-friendly, preserves Apple's Live Activity budget).
   - Refreshes `stale-date: now + 15m`.
3. **End (`active -> 0`):** When `working + blocked + error == 0`, relay sends `event: "end"` with `content-state: {0, 0, 0, done: 1}` (`All done` brief state) and `dismissal-date: now + 90s`. Invalid tokens (`410 Unregistered` / `400 BadDeviceToken`) are pruned via the existing `ErrBadToken` flow.

### 4.3 Deep Link Behavior
- Lock Screen card and Dynamic Island Expanded view bind `.widgetURL(URL(string: "tunn://inbox"))` (`CFBundleURLSchemes: ["tunn"]` in `Runner/Info.plist`).
- Tapping opens the app straight to the **Inbox** tab (URL carries zero node/tab identifiers) and triggers an immediate E2EE room snapshot refresh.

### 4.4 Privacy Toggle Copy (Default: Off, iOS 17+)
- **Title:** `Live Activity & Dynamic Island`
- **Description:**
  > Show aggregate agent counts (`working`, `blocked`, `error`) on your Lock Screen and Dynamic Island.
  > Privacy note: Apple's Live Activity pushes cannot be end-to-end encrypted. Only anonymous room-level counts are sent through the relay and APNs — never node names, paths, commands, or terminal text.
- Disabling immediately ends any local Activity (`.immediate`) and unregisters Live Activity tokens from the relay.

### 4.5 Xcode `WidgetExtension` & `ios-release` Signing Impact
- **New target:** `TunnLiveActivity` (`<bundle>.LiveActivity`, `WidgetKit` + `ActivityKit`, `IPHONEOS_DEPLOYMENT_TARGET = 17.0`), embedded in `Runner.app/PlugIns/`.
- **`Runner/Info.plist`:** Add `NSSupportsLiveActivities = true` and `CFBundleURLTypes` (`tunn`).
- **No App Groups required for v1:** Existing `Runner` and `NotificationService` share `keychain-access-groups` only (no App Groups). Because ActivityKit delivers `ContentState` directly to the extension, pinning the Lock Screen/Island surface to `AppPalette.tunn` avoids adding an App Group entitlement and avoids invalidating existing main App / NSE provisioning profiles.
- **Release script (`scripts/release-ios.sh`):**
  - Register a 3rd App ID `<bundle>.LiveActivity` in Apple Developer Portal (main App ID's existing `Push Notifications` capability already covers `liveactivity` pushes).
  - Add `CODE_SIGN_STYLE = "$(TUNN_LA_CODE_SIGN_STYLE)"` in `project.pbxproj` (default `Automatic` in `SigningDefaults.xcconfig`), mirroring `TUNN_NSE_CODE_SIGN_STYLE`.
  - Add optional `TUNN_IOS_LA_PROFILE_NAME` / `TUNN_IOS_LA_PROFILE_UUID` to resolve-or-create the App Store profile and append the 3rd `provisioningProfiles` entry in the generated manual `ExportOptions.plist`.

---

## 5. Approved Decisions

1. **Visual direction:** **Option A — Minimalist Numeric Pulse** (~64pt Lock Screen card, single-band layout with `>_` brand plate, tabular aggregate counts, subtle monochrome `• Working` pill, warm coral `Blocked`, danger red `Error`, mint `✓ Done`, and Dynamic Island Minimal/Compact/Expanded surfaces).
2. **Privacy / aggregation route:** **Approach 1** — opt-in desensitized room-level integer counts aggregated on the relay, delivered via APNs `liveactivity` (iOS) and FCM `live_summary` data-only messages (Android), with zero PII (no node names, paths, commands, or terminal text).
3. **Palette scope for v1:** Pinned to `AppPalette.tunn` dark & light tokens with **no App Groups** in v1, keeping existing `Runner` and `NotificationService` App IDs and provisioning profiles untouched.
4. **Remote start & Android scope:** iOS 17.2+ `push-to-start` (with iOS 17.0–17.1 foreground-start fallback) plus Android silent ongoing Live Status notification (`tunn_agent_live` channel) driven by FCM `live_summary` and foreground sync.
5. **Deep link:** `tunn://inbox` (iOS `.widgetURL` + `CFBundleURLTypes`; Android `EXTRA_OPEN_INBOX` + `tunn://inbox` intent filter) routing straight to the Inbox tab and refreshing the room snapshot.
