# Paired Paths Checklist

Whenever a change touches one side of a paired path, check whether the other side should share the logic or stay in sync:

- `dial` ↔ `ping` (`internal/x/link/dial` live dial vs `internal/device/ping` `tunn ping` probes)
- `device/cli` ↔ `device/relayssh` (`internal/device/cli` desktop SSH vs `internal/device/relayssh` embedded relay client)
- `link/dial` ↔ `link/listener` (`internal/x/link/dial` caller vs `internal/x/link/listener` node candidate/STUN/punch/transport assumptions)
- `iOS Swift` ↔ `Android Kotlin` (mobile platform integrations & lifecycle)
