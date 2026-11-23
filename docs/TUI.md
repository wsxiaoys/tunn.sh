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

## v3 layout (terminal.shop-style)

Full-screen alt screen, a fixed-width frame (≤ 76 cols) centered both ways:

```
┌──────────┬─────────────┬────────┬────────┐
│ tunn.sh  │ d dashboard │ k keys │ ? help │   tab bar
└──────────┴─────────────┴────────┴────────┘
            (fixed-height body, centered)
   key · conns/max ssh · streams · uptime        status (once)
──────────────────────────────────────────────
            tab switch   q quit                  hints
```

Each fact appears in exactly one place (the old "Session" card duplicated
the keys table and the throughput cards):

| Info | Where |
| --- | --- |
| your ↓/↑ rate, cap, utilization, history, totals | dashboard |
| all active keys (conns, streams, rates), aggregate rate | keys tab |
| usage commands, cap/limit explanation | help tab |
| your key, ssh conns, live streams, uptime | footer status line |

Keys: `d`/`k`/`?` (or `1`/`2`/`3`) jump to a tab, `tab`/`shift+tab` cycle, `q` quits.
Defaults changed to `-down 64KB/s -up 16KB/s`.

## Splash + tunnel transition

On connect (`internal/tui/splash.go`, 25 fps animation tick separate from the
1 s sampler):

1. **Reveal** (0–1 s): ANSI-Shadow `tunn.sh` logo sweeps in left→right in a
   purple gradient (`Brand → BrandHi → BrandGlow`, shadow strokes in
   `BrandDeep`) with a diagonal white shimmer riding the reveal edge.
2. **Hold** (to ~2.6 s): "press any key" blinks; shimmer re-sweeps.
3. **Tunnel** (~0.7 s): concentric rings fly outward within the centered 70%
   of the screen — far rings thin and dim, near rings heavy and bright
   purple — then the dashboard appears.

Any key skips ahead (splash → tunnel → dashboard); `q` quits at any point.
Terminals narrower than the logo get a plain-text wordmark.
