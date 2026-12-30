# Hardware & Biometric SSH Keys

You can back your desktop **device** identity with a hardware or biometric SSH
key—such as MacBook Secure Enclave (Secretive), a YubiKey / FIDO2 security key,
Linux TPM 2.0 (`ssh-tpm-agent`), Windows Hello, or any standard SSH agent—so
the private key never leaves secure hardware.

`tunn` reads `IdentityAgent`, `IdentityFile`, and `IdentitiesOnly` automatically
via `ssh -G` across `:22`, `:443` WebSocket fallback, `tunn up` Exit Node, and
`tunn expose`.

## Example: MacBook Secure Enclave (Secretive)

Create a key in Secretive **without** checking *Require Authentication*:

- The private key still lives exclusively inside Apple's Secure Enclave and
  cannot be exported or copied off the Mac.
- `ssh tunn.sh`, `ssh tunn.sh info`, `scp -r skills@tunn.sh:tunn`, peer SSH
  (`ssh <peer>.tunn`), `tunn up`, `tunn expose`, and local AI agents all work
  without prompt fatigue.

Export the public key once to `~/.ssh/tunn_secretive.pub` (if Secretive holds
multiple keys, keep only the desired key's line in `~/.ssh/tunn_secretive.pub`,
or copy that key's public key from Secretive):

```sh
SSH_AUTH_SOCK=~/Library/Containers/com.maxgoedjen.Secretive.SecretAgent/Data/socket.ssh \
  ssh-add -L > ~/.ssh/tunn_secretive.pub
```

Point `~/.ssh/config` at the exported `.pub` file and Secretive's agent socket:

```sshconfig
Host tunn.sh *.tunn
  IdentityAgent ~/Library/Containers/com.maxgoedjen.Secretive.SecretAgent/Data/socket.ssh
  IdentityFile ~/.ssh/tunn_secretive.pub
  IdentitiesOnly yes
```

Exporting the `.pub` file outside `~/Library/Containers/` avoids macOS App
Container TCC blocking terminals (such as Ghostty), IDE terminals, or
background tools like `tunn` from reading
`~/Library/Containers/.../PublicKeys/*.pub` (`Operation not permitted`), while
the exported `~/.ssh/tunn_secretive.pub` and Secretive's `IdentityAgent` socket
work across all terminals without TCC errors. If Secretive holds multiple keys
(for example, both a silent key and a Touch ID key), pinning that single `.pub`
file with `IdentityFile` and `IdentitiesOnly yes` also ensures agent key
ordering never unexpectedly triggers the Touch ID key.

> **What about Touch ID-gated keys?** Using a Touch ID key in Secretive is
> possible, but avoiding prompt fatigue across `ssh tunn.sh info`,
> `skills@tunn.sh`, peer SSH, and local AI agents requires either SSH
> connection multiplexing (`ControlMaster` / `ControlPersist`) or a carefully
> designed SSH config hierarchy. For most people, a notify-only Secure Enclave
> key above is the recommended setup. If you prefer Touch ID, add
> `ControlPersist` so one tap covers up to 8 hours (until the Mac sleeps or
> changes networks):
>
> ```sshconfig
> Host tunn.sh *.tunn
>   IdentityAgent ~/Library/Containers/com.maxgoedjen.Secretive.SecretAgent/Data/socket.ssh
>   IdentityFile ~/.ssh/tunn_secretive.pub
>   IdentitiesOnly yes
>   ControlMaster auto
>   ControlPath ~/.ssh/cm-%C
>   ControlPersist 8h
>   ServerAliveInterval 30
> ```

## Other platforms & agents

Other hardware-backed SSH agents follow the same pattern—point `IdentityAgent`
(or `SSH_AUTH_SOCK`) at your agent's Unix socket or Windows named pipe:

- **Linux TPM 2.0 (`ssh-tpm-agent`):** Point `IdentityAgent` at the
  `ssh-tpm-agent` socket (for example `$XDG_RUNTIME_DIR/ssh-tpm-agent.sock`).
- **Windows Hello / Win32-OpenSSH:** Load your key into `openssh-ssh-agent` (or
  any agent exposing `\\.\pipe\openssh-ssh-agent` or a configured
  `IdentityAgent` pipe).
- **YubiKey / FIDO2 (`sk-ssh-ed25519` / `sk-ecdsa-sha2-nistp256`):** Load the
  key into `ssh-agent` (`ssh-add`, required for `:443` fallback and `tunn up`
  Exit Node). `tunn.sh` enforces FIDO2 **User Presence** (`flags & 0x01`,
  rejecting `-O no-touch-required`), prints a touch hint to `stderr` on
  interactive terminals, and works with `ControlMaster` / `ControlPersist` to
  reuse an authenticated session across commands.

## Device vs. Node boundary

Touch-required and biometric hardware keys are intended for **Device**
(interactive caller) keys. Unattended 24/7 **Node** daemons (`tunn connect`)
should continue using an unattended key—either the dedicated
`~/.local/share/tunn.sh/host_ed25519` node key or a non-touch TPM key—so
background reconnects and reboots never block waiting for a human touch.

## Why per-sign Touch ID gets noisy

Two mechanics combine to make per-sign Touch ID frustrating when placed on your
default SSH path:

1. **OpenSSH authenticates before sending the command:** `USERAUTH` happens
   before the relay sees whether you ran `ssh tunn.sh info`,
   `scp -r skills@tunn.sh:tunn ~/.agents/skills/`, or the room admin TUI. A
   per-sign Touch ID key on `Host tunn.sh` (or `Host *.tunn`) therefore prompts
   on read-only lookups, peer connections, and local AI agent calls alike.
2. **Apple's Secure Enclave has no multi-hour cache:** A Secretive key with
   *Require Authentication* enabled prompts on every new SSH handshake rather
   than remembering your fingerprint for several hours.
