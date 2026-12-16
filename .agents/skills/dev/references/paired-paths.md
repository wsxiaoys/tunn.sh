# Paired Paths Checklist

Whenever a change touches one side of a paired path, check whether the other side should share the logic or stay in sync:

- `dial` ↔ `ping` (`internal/dial` live dial vs `tunn ping` probes)
- `dialcli` ↔ `RelayClient` (`internal/dialcli` desktop SSH vs embedded relay client)
- `dial` ↔ `node` (caller vs node candidate/STUN/punch/transport assumptions)
- `iOS Swift` ↔ `Android Kotlin` (mobile platform integrations & lifecycle)
