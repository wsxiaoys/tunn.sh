# PLAN — Persistent Inbox (`Unread` / `All` + iOS NSE Queue)

**Status:** In progress  
**One-liner:** Upgrade Inbox from an ephemeral live-state projection to a locally persisted reminder inbox with a clean 2-state (`unread` / `read`), 2-tab (`Unread` | `All`) model, auto-read, 7-day / 200-item history retention, race-free blocked resolution, and background APNs capture via iOS `NotificationService`.

No backward compatibility (clean break): replaces `InboxAckRepository` (`tunn.inbox_acks.v1`) and earlier `tunn.inbox.v2` storage with `InboxRepository` (`tunn.inbox.v3`).

---

## 1. Why

Previously, `Inbox` (`projectInbox(room, ackedSince)`) was a pure stateless projection of live online `blocked`, `error`, and `done` agents:
- As soon as an agent transitioned back to `working`/`idle`, closed its tab, or went offline, it disappeared without a trace.
- Viewing or tapping a `done` agent immediately acked and hid it.
- Background APNs alerts received while the app was closed were never recorded if the agent recovered before the user opened the app.

A 2-state (`unread` / `read`) + 2-tab (`Unread` | `All`) model keeps triage zero-friction without a separate Archive bucket: `Unread` is the focused action queue (`needsAttention`), while `All` is the chronological 7-day history.

---

## 2. Design

### States & Filters
- **Item status:** `unread`, `read` (no `archived` state).
- **Attention predicate (`needsAttention`):** `entry.status == InboxItemStatus.unread || isLiveBlocked` (where `isLiveBlocked = isLiveAlert && entry.alertState == AgentState.blocked`).
- **Top segmented filter:**
  - `Unread` (default, shows `Unread (N)` when `unreadCount > 0`): items with `needsAttention == true`, sorted by urgency.
  - `All`: all persisted entries, sorted chronologically newest-first.
- **Nav tab badge:** `badgeCount == unreadItems.length` (every item with `needsAttention == true`, so an active blocker never hides behind "read").

### Canonical Identity & Deduplication
Both live `RoomInfo` snapshots and iOS `NotificationService` decrypted push alerts construct the same canonical entry id:
- When `since` is non-empty: `"$nodeName:$tab:${state.name}:$since"`.
- When `since` is empty: push uses `"$nodeName:$tab:${state.name}:push:$envelopeId"`; live uses `"$nodeName:$tab:${state.name}:live"`.

### Lifecycle Rules & Race-Condition Handling
1. **Ingest:**
   - Live `RoomInfo` (`status == RoomStatus.ready`): online `blocked` / `error` / `done` agents create `unread` entries (or refresh metadata & clear `resolvedAt` if already recorded). Entries whose `(node, tab, alertState, since)` is no longer live get `resolvedAt = now` (if not already set).
   - iOS `NotificationService` queue: decrypted alerts are persisted in the existing shared keychain access group (`service = "sh.tunn.push.inbox"`, `account = envelope.id`, capped at 100 items) — zero new entitlements required. On app launch / foreground resume, `PushService.drainDeliveredAlerts()` drains and deletes only the exact read IDs, ingesting matching-room alerts as `unread` (deduplicated against live state), and immediately calls `maybeAutoReadViewedTab()` so alerts drained while already viewing `(node, tab)` in Terminal auto-mark as `read`.
2. **Race-Free Blocked Resolution & Auto-Read:**
   - **Tapping an online Inbox item (`markOpened`):** marks the entry `read` (even for live `blocked`) and opens Terminal. Because `needsAttention` still includes `isLiveBlocked`, an active blocker remains in `Unread` and in the badge while still `blocked`, and auto-clears cleanly the moment the watcher delivers `working` — even if the user approved in Terminal and swiped Back before the watcher update arrived.
   - **Tapping an offline Inbox item:** shows a `'{nodeName} is offline'` SnackBar and does **not** mark the item `read`, keeping it in `Unread` until the node returns online or the user manually swipes it read.
   - **Push / in-app alert banner tap (`navigateToAgentTarget`):** when the target node is online, marks `(nodeName, tab)` as `read` immediately via `markTabRead` even if the user backs out before SSH finishes populating `activeTab`.
   - **Actively viewing `(node, tab)` in `TerminalPage`:** marks matching `unread` entries as `read`.
3. **Manual Actions:**
   - Live `blocked` items have `canMarkRead == false`: swipe is disabled (`DismissDirection.none`) and `Mark all read` skips them.
   - In `Unread`: swipe left (`endToStart`) marks a markable item `read` and removes it from `Unread`.
   - In `All`: swipe left (`endToStart`) toggles `Read` ↔ `Unread` and snaps back cleanly.
   - AppBar action: `Mark all read` (`done_all`) is shown only when `projection.hasMarkableUnreadItems` is true (hidden when only live `blocked` items remain) and skips live `blocked` entries.
4. **Per-Tab Superseding & History Housekeeping:**
   - **Per-tab auto-superseding:** When a new live alert (or newer push alert) arrives for `(node, tab)`, older non-live `unread` resolved reminders for the same `(node, tab)` are automatically marked `read` so `Unread` stays focused while `All` preserves the full timeline.
   - **Auto-purge:** `unread` entries and still-live (`resolvedAt == null`) `read` entries are never purged (preventing an old live `done` from being deleted and re-ingested as a brand-new `unread` alert). Resolved `read` entries (`status == read && resolvedAt != null`) are retained using anchor `max(readAt ?? resolvedAt, resolvedAt)`: purged after **7 days** (`kInboxHistoryMaxAge`) and capped at **200** entries (`kInboxHistoryMaxCount`, newest kept).

### Ordering & Visuals
- `Unread`: live `blocked` (oldest `since` first) → live `error` (newest first) → live `done` (newest first) → unread resolved reminders (newest `receivedAt` first).
- `All`: chronological newest-first by parsed `since` (falling back to `receivedAt`), tie-breaking by `receivedAt` desc, `nodeName`, `tab`, `id`.
- Unread rows show an accent dot; rows with `needsAttention` use elevated card surface and stronger weight; read non-blocked rows (including read live `done`/`error` and resolved entries) render dimmed with subtle outlined status pills.
- Resolved rows combine origin and current state in a single concise muted pill: `Origin · State` (e.g. `Done · Working`, `Blocked · Working`, `Error · Offline`, `Done · Closed`).

---

## 3. Verification
- Flutter unit tests for domain reconciliation, deduplication, `needsAttention`, race-free blocked resolution, auto-read, per-tab superseding, 7-day / 200-item housekeeping, and `KvInboxRepository` (`tunn.inbox.v3`) persistence.
- Flutter widget tests for `InboxPage` 2-segment bar, `Mark all read` visibility/skip behavior, swipe gestures, dimmed read styling, `Origin · State` resolved pills, narrow 320pt layout, offline-tap preservation, and `AppShell` badge + auto-read + push drain integration.
- Swift unit tests (`RunnerTests`) for `PushInboxQueueStore` enqueue, drain, dedup, and cap behavior.
- Offscreen before/after golden screenshots embedded in PR body.
- Independent review subagent loop until clean.
