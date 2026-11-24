# TUI plan — tunn.sh

Status: in progress · Last updated: 2026-11-23

## Why the MVP TUI looks plain

The framework was never the problem: we already run Bubble Tea, the same
runtime Crush uses. What Crush has and we didn't:

| Gap | Cause | Fix |
| --- | --- | --- |
| No color/styling | `View()` was raw `fmt.Fprintf` text | lipgloss styles + a central `Theme` |
| Colors wrong/missing over SSH | v1 lipgloss renderer inspected the *server's* stdout | Bubble Tea v2 detects the client profile from the session env/TERM |
| Not full-screen, leaves scrollback junk | no alt screen | `tea.WithAltScreen()` |
| Static, not "live" | numbers only | gradient utilization bars + rolling sparklines |
| No layout | fixed-width text columns | bordered cards, responsive (row ≥ 84 cols, stacked below) |
| Ad-hoc key handling / hint text | string switch | `bubbles/key` + `bubbles/help` (`?` toggles details) |

## Phases

- [x] T1 Theme (`internal/tui/theme.go`): palette + styles bound to a session renderer.
- [x] T2 Widgets (`internal/tui/widgets.go`): gradient bar, sparkline, card, byte formatting.
- [x] T3 Layout (`internal/tui/model.go`): header (brand, live dot, uptime, key),
      Download / Upload / Session cards, keys table, help footer.
- [x] T4 Wiring (`internal/server/server.go`): alt screen, min color profile.
- [x] T5 Tests: LF-only output, width never exceeds terminal, narrow layout, colors emitted.

- [x] T6 Migrated to the v2 stack (`charm.land/*`): bubbletea v2.1, lipgloss v2.1,
      bubbles v2.2, wish v2.0, charm.land/ssh. Declarative `tea.View` (alt screen,
      window title), automatic per-client color downsampling (no `MakeRenderer`),
      light/dark palette via `tea.RequestBackgroundColor`, `lipgloss.Blend1D` gradients.
      Note: lipgloss v2 `Width` is border-box (includes border + padding).

## Later (optional)

- Event log pane (recent forwards: dest host, bytes, duration) — needs the proxy
  to publish events to the registry.
- Admin view (all keys) vs. user view (own key only) for privacy.

## Layout: one user, one screen

One SSH key is one user, and the session screen is only ever about *you*.
There is no keys/users view (also avoids leaking other users' fingerprints
and traffic). The TUI reads only `registry.StatsFor(yourFingerprint)`.

```
┌──────────┬─────────────┬───────────┬─────────┬──────────┐
│ tunn.sh  │ ● tunneling │ 2 streams │ 1/3 ssh │ up 3m12s │   header (status, once)
└──────────┴─────────────┴───────────┴─────────┴──────────┘
↓ download                                  48 KB/s / 64 KB/s
███████████████████████████████████████░░░░░░░░░░░░░░  75%
▁▂▃▄▅▆▇█▁▂▃▄▅▆▇█▁▂▃▄▅▆▇█▁▂▃▄▅▆▇█▁▂▃▄▅▆▇█▁▂▃▄▅▆▇█▁▂▃
total 48 KB                          peak 63 KB/s · last 4m
↑ upload …
──────────────────────────────────────────────────────────
                 ? help   q quit (closes tunnel)              footer (hints only)
```

| Info | Where |
| --- | --- |
| state, live streams, ssh sessions, uptime | header (cells drop from the right on narrow terminals) |
| your ↓/↑ rate, limit, utilization, history, totals | body |
| usage commands, limits, your fingerprint | help (`?` toggles, `esc` back) |

## Splash + transition

On connect (`internal/tui/splash.go`, 25 fps animation tick separate from the
1 s sampler):

1. **Reveal** (0–1 s): ANSI-Shadow `tunn.sh` logo sweeps in left→right in a
   purple gradient with a diagonal white shimmer riding the reveal edge.
2. **Hold** (to ~2.6 s): "press any key" blinks; shimmer re-sweeps.
3. **Fade** (0.4 s): the logo blends into the terminal background (the real
   color, via `tea.BackgroundColorMsg`).
4. **Open** (0.5 s, ease-out): the dashboard is revealed from the middle row
   outward. No extra shapes — only the dashboard's own content is drawn.

Any key skips ahead (splash → transition → dashboard); `q` quits at any point.
Terminals narrower than the logo get a plain-text wordmark.
