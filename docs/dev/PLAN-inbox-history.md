# PLAN — Persistent Inbox (Unread / Read / Archived + iOS NSE Queue)

**Status:** In progress  
**One-liner:** Upgrade Inbox from an ephemeral live-state projection to a locally persisted reminder inbox with `Unread / Read / Archived` lifecycle, auto-read, auto-archive, auto-purge, and background APNs capture via iOS `NotificationService`.

No backward compatibility (clean break): replaces `InboxAckRepository` (`tunn.inbox_acks.v1`) and `ackedSince` with `InboxRepository` (`tunn.inbox.v2`).

---

## 1. Why

Previously, `Inbox` (`projectInbox(room, ackedSince)`) was a pure stateless projection of live online `blocked`, `error`, and `done` agents:
- As soon as an agent transitioned back to `working`/`idle`, closed its tab, or went offline, it disappeared without a trace.
- Viewing or tapping a `done` agent immediately acked and hid it.
- Background APNs alerts received while the app was closed were never recorded if the agent recovered before the user opened the app.

Users could not tell what reminders had actually arrived.

---

## 2. Design

### States & Filters
- **Item status:** `unread`, `read`, `archived`.
- **Top segmented filter:** `Inbox` (all non-archived: `unread` + `read`) | `Unread` (`unread` only) | `Archived` (`archived` only).
- **Nav tab badge:** counts `unread` items plus any non-archived live `blocked` item (so an active blocker never hides behind "read").

### Canonical Identity & Deduplication
Both live `RoomInfo` snapshots and iOS `NotificationService` decrypted push alerts construct the same canonical entry id:
- When `since` is non-empty: `"$nodeName:$tab:${state.name}:$since"`.
- When `since` is empty: push uses `"$nodeName:$tab:${state.name}:push:$envelopeId"`; live uses `"$nodeName:$tab:${state.name}:live"`.

### Lifecycle Rules
1. **Ingest:**
   - Live `RoomInfo` (`status == RoomStatus.ready`): online `blocked` / `error` / `done` agents create `unread` entries (or refresh metadata & clear `resolvedAt` if already recorded). Entries whose `(node, tab, alertState, since)` is no longer live get `resolvedAt = now` (if not already set).
   - iOS `NotificationService` queue: decrypted alerts are persisted in the existing shared keychain access group (`service = "sh.tunn.push.inbox"`, `account = envelope.id`, capped at 100 items) — zero new entitlements required. On app launch / foreground resume, `PushService.drainDeliveredAlerts()` drains and deletes only the exact read IDs, ingesting matching-room alerts as `unread` (deduplicated against live state).
2. **Auto-read:**
   - Tapping an Inbox item marks it `read` (and keeps it in Inbox).
   - Actively viewing `(node, tab)` in `TerminalPage` marks matching `unread` entries as `read`.
3. **Manual actions:**
   - Swipe left (`endToStart`): Archive (disabled for still-live `blocked` items); in `Archived`, Unarchive (restores to `read` with a fresh `readAt` grace window).
   - Swipe right (`startToEnd`): Toggle `Read` / `Unread` (in `Archived`, restores to `unread`).
   - AppBar icon actions: compact `Mark all read` (`done_all`) when unread > 0 in `Inbox`/`Unread` and `Archive read` (`inventory_2`) when resolved read items exist in `Inbox`, keeping cards immediately below the segmented filter bar.
4. **Per-tab superseding, Auto-archive & Auto-purge:**
   - **Per-tab auto-superseding & resume-working auto-archive:** When a new live alert (or newer push alert) arrives for `(node, tab)`, or when an online agent on `(node, tab)` resumes `working`, any newly resolved non-archived reminder for the same `(node, tab)` is automatically archived so `Inbox` stays clean while preserving full history in `Archived` (manually unarchived reminders are preserved).
   - **Auto-archive:** `status == read` AND `resolvedAt != null` AND `now - max(readAt, resolvedAt) >= 1 hour` → `status = archived`, `archivedAt = now`.
   - **Auto-purge:** `archived` entries older than **7 days** (`now - (archivedAt ?? receivedAt) >= 7d`) are pruned, and total `archived` entries are capped at **200** (oldest dropped first).

### Ordering & Visuals
- `Inbox` / `Unread`: live `blocked` (oldest `since` first) → live `error` (newest first) → live `done` (newest first) → resolved reminders (newest `receivedAt` first).
- `Archived`: newest `archivedAt ?? receivedAt` first.
- Unread rows show an accent dot and stronger title weight; read rows have no dot and softer visual weight.
- Resolved rows keep a subtle muted tint on the leading icon well and retain their original alert status pill label in muted/outlined style.

---

## 3. Verification
- Flutter unit tests for domain reconciliation, deduplication, auto-read, auto-archive, auto-purge, and `InboxRepository` persistence.
- Flutter widget tests for `InboxPage` filters, swipe actions, unread/read/resolved rendering, and `RoomShell` badge + auto-read + push drain integration.
- Swift unit tests (`RunnerTests`) for `PushInboxQueueStore` enqueue, drain, dedup, and cap behavior.
- Offscreen before/after golden screenshots embedded in PR body.
- Independent review subagent loop until clean.
