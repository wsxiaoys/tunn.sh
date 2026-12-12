# probe.md — raw output, per OS and per probe

Everything below is pasted from the workflow's own job log and from the
artifact it uploads (`/tmp/tunn-probe-evidence.md`, artifact
`tunn-probe-<os>-<phase>-<run id>`); nothing here is reconstructed. Run pages:

| phase | runner | run |
| --- | --- | --- |
| D | ubuntu-latest | https://github.com/wsxiaoys/tunn.sh/actions/runs/49008881031 |
| D | macos-latest | https://github.com/wsxiaoys/tunn.sh/actions/runs/49008890181 |
| A | ubuntu-latest | https://github.com/wsxiaoys/tunn.sh/actions/runs/49008997206 |
| A | macos-latest | https://github.com/wsxiaoys/tunn.sh/actions/runs/49009000561 |
| C | ubuntu-latest | https://github.com/wsxiaoys/tunn.sh/actions/runs/49009003361 |
| C | macos-latest | https://github.com/wsxiaoys/tunn.sh/actions/runs/49009365141 |

All six runs were dispatched on branch `spike/tunn-on-ci` with the workflow file
at revision
`3e437a19`,
which is the last commit that changed the workflow:
`gh workflow run tunn-probe.yml --ref spike/tunn-on-ci -f os=<os> -f phase=<phase>`.
The two phase C runs are phase C's first half only: they restore the room member
key from the repository secret and run the code-less rejoin. There is no phase B
run because B needs a node invite code minted in the room TUI, which this seat
cannot open (see README.md, "the blocker").

---

## phase D — platform facts and fallbacks

### ubuntu-latest (`ubuntu-26.04`, runner 2.338.2, Azure westus2, user `runner`)

```text
### run context

Linux 7.0.0-1020-azure x86_64 · runner Linux/X64 · image ubuntu26 20261129.15.1 · phase D · sleep 0s · client advertised by the relay will be linux/amd64

### id

```console
$ id
uid=1001(runner) gid=1001(runner) groups=1001(runner),4(adm),100(users),112(docker),999(systemd-journal)
[exit 0]
```

### /dev/net/tun and /dev/tun* (Linux TUN; macOS has no /dev/tun*)

```console
$ sh -c ls -l /dev/net/tun 2>&1; ls -l /dev/tun* 2>&1; true
crw-rw-rw- 1 root root 10, 200 Dec 12 18:16 /dev/net/tun
ls: cannot access '/dev/tun*': No such file or directory
[exit 0]
```

### sudo -n true (passwordless sudo available?)

```console
$ sudo -n true

[exit 0]
```

### systemd --user (Linux user service)

```console
$ sh -c command -v systemctl >/dev/null 2>&1 && { systemctl --user is-system-running 2>&1 || true; } || echo "no systemctl on PATH"
running
[exit 0]
```

### launchd (macOS user service domain)

```console
$ sh -c command -v launchctl >/dev/null 2>&1 && { launchctl print "gui/$(id -u)" 2>&1 | head -3; } || echo "no launchctl on PATH"
no launchctl on PATH
[exit 0]
```

### user linger / XDG_RUNTIME_DIR

```console
$ sh -c echo "XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-<unset>}"; ls -ld "${XDG_RUNTIME_DIR:-/run/user/$(id -u)}" 2>&1; true
XDG_RUNTIME_DIR=/run/user/1001
drwx------ 4 runner runner 160 Dec 12 18:16 /run/user/1001
[exit 0]
```

### relay HTTPS /healthz

```console
$ curl -fsS --max-time 25 https://tunn.sh/healthz
ok
[exit 0]
```

### relay HTTPS /install.sh (first 8 lines)

```console
$ sh -c curl -fsSL --max-time 25 https://tunn.sh/install.sh | head -8
#!/bin/sh
# tunn.sh installer — pipe me to sh:  curl -fsSL https://tunn.sh/install.sh | sh
set -eu
umask 077
# Install the tunn client at $cache/tunn, then run `tunn install` so you can
# choose what to set up. Best effort: without it the fallback block uses ProxyJump.
ssh_cmd=${TUNN_SSH:-ssh}
cache=${TUNN_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/tunn.sh}
[exit 0]
```

### no managed ssh config exists yet (what a fresh runner looks like)

```console
$ sh -c ls -l "$HOME/.ssh/config" 2>&1; true
ls: cannot access '/home/runner/.ssh/config': No such file or directory
[exit 0]
```

### relay TCP :22 accepts an SSH session (throwaway key: expect a room refusal, not a timeout)

```console
$ sh -c ssh-keygen -t ed25519 -N '' -C throwaway -f /home/runner/work/_temp/throwaway -q; ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /home/runner/work/_temp/throwaway tunn.sh info
Warning: Permanently added 'tunn.sh' (ED25519) to the list of known hosts.
tunn.sh: permission denied (this key is not in a room)
[exit 1]
```

### relay-only jump to an in-room node with a throwaway key (expect publickey refusal)

```console
$ sh -c ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /home/runner/work/_temp/throwaway -J tunn.sh laptop 'hostname'
runner@tunn.sh: Permission denied (publickey).
Connection closed by UNKNOWN port 65535
[exit 255]
```

### pull the relay edge over UDP/QUIC signalling (throwaway key: expect an auth refusal, not a timeout)

```console
$ sh -c ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /home/runner/work/_temp/throwaway -p 443 tunn.sh info
banner exchange: Connection to 149.248.193.152 port 443: invalid format
[exit 255]
```

### relay /dl/linux/amd64 vs the sum /install.sh pins

curl exit: 0
bytes:               14733472
sha256 served:       03a62403eb8e7be90edfe765c743b0488490dab8258583627ce04782acf67ff0
sha256 install.sh:   03a62403eb8e7be90edfe765c743b0488490dab8258583627ce04782acf67ff0
match:               yes
install.sh line:       'linux/amd64') sum=03a62403eb8e7be90edfe765c743b0488490dab8258583627ce04782acf67ff0 ;;

### the served /dl binary runs

```console
$ sh -c chmod +x "/home/runner/work/_temp/dl-tunn" && "/home/runner/work/_temp/dl-tunn" version
tunn linux/amd64 (7717df5b4413)
[exit 0]
```

### install the dialer (curl -fsSL https://tunn.sh/install.sh | sh)

```console
$ sh -c curl -fsSL --max-time 25 https://tunn.sh/install.sh | sh
tunn.sh: fetching tunn client (linux/amd64)
tunn.sh: warning: could not fetch agent skill: exit status 255: runner@tunn.sh: Permission denied (publickey).
✔ installed tunn
  binary       /home/runner/.cache/tunn.sh/tunn (linked ~/.local/bin/tunn)
  ssh config   ~/.ssh/config (Host *.tunn)
  agent skill  skipped (unavailable)
  auto update  enabled
[exit 0]
```

### tunn version

```console
$ /home/runner/.cache/tunn.sh/tunn version
tunn linux/amd64 (7717df5b4413)
[exit 0]
```

### tunn status (installed, not a node)

```console
$ /home/runner/.cache/tunn.sh/tunn status
tunn node: stopped
  mode:    none
  log:     /home/runner/.local/state/tunn.sh/daemon.log
  binary:  /home/runner/.cache/tunn.sh/tunn
web:     not installed
[exit 1]
```

### tunn netcheck (NAT class / mapped endpoint / relay RTT, no membership needed)

```console
$ /home/runner/.cache/tunn.sh/tunn netcheck
nat          cone
stun         tunn.sh:3478 · rtt 47ms (2nd stun.chat.bilibili.com:3478,stun.cloudflare.com:3478)
external     20.64.222.162:12352
hairpin      yes
local        10.1.0.202:56321
             172.17.0.1:56321
relay        tunn.sh · rtt 53ms · region sjc
portal       captive portal detected — sign in at https://tunn.sh/generate_204
note         stun leg tunn.sh:3478 → mapped 20.64.222.162:12352
note         stun leg stun.chat.bilibili.com:3478 → mapped 20.64.222.162:12352
note         stun leg stun.cloudflare.com:3478 → mapped 20.64.222.162:12352
[exit 0]
```

### tunn netcheck --json

```console
$ /home/runner/.cache/tunn.sh/tunn netcheck --json
{"nat":"cone","stun_server":"tunn.sh:3478","stun_secondary":"stun.chat.bilibili.com:3478,stun.cloudflare.com:3478","stun_rtt_ms":42,"external":"20.64.222.162:12353","hairpin":true,"local":[{"type":"host","host":"10.1.0.202","port":35937},{"type":"host","host":"172.17.0.1","port":35937}],"relay":{"host":"tunn.sh","rtt_ms":77,"region":"sjc"},"captive_portal":true,"portal_url":"https://tunn.sh/generate_204","notes":["stun leg tunn.sh:3478 → mapped 20.64.222.162:12353","stun leg stun.chat.bilibili.com:3478 → mapped 20.64.222.162:12353","stun leg stun.cloudflare.com:3478 → mapped 20.64.222.162:12353"]}
[exit 0]
```

### dialer on PATH?

```console
$ sh -c command -v tunn || echo "not on PATH; the installer links \$HOME/.local/bin/tunn -> \$HOME/.cache/tunn.sh/tunn"
/home/runner/.local/bin/tunn
[exit 0]
```

### managed ssh block written by the installer

```console
$ sh -c sed -n "1,60p" "$HOME/.ssh/config" 2>&1; true
# >>> tunn.sh connect (managed) >>>
Host tunn.sh
  ProxyCommand ~/.local/bin/tunn dial -- %h %p
Host *.tunn
  ProxyCommand ~/.local/bin/tunn dial -- %h %p
  ServerAliveInterval 0
# <<< tunn.sh connect (managed) <<<
[exit 0]
```

### does the dialer install register a user service?

```console
$ sh -c systemctl --user list-units --type=service 2>/dev/null | grep -i tunn || launchctl list 2>/dev/null | grep -i tunn || echo "no tunn user service registered by the dialer install (a dialer is not a node)"
no tunn user service registered by the dialer install (a dialer is not a node)
[exit 0]
```

===== evidence (/tmp/tunn-probe-evidence.md) =====

### run context

Linux 7.0.0-1020-azure x86_64 · runner Linux/X64 · image ubuntu26 20261129.15.1 · phase D · sleep 0s · client advertised by the relay will be linux/amd64

### id

```console
$ id
uid=1001(runner) gid=1001(runner) groups=1001(runner),4(adm),100(users),112(docker),999(systemd-journal)
[exit 0]
```

### /dev/net/tun and /dev/tun* (Linux TUN; macOS has no /dev/tun*)

```console
$ sh -c ls -l /dev/net/tun 2>&1; ls -l /dev/tun* 2>&1; true
crw-rw-rw- 1 root root 10, 200 Dec 12 18:16 /dev/net/tun
ls: cannot access '/dev/tun*': No such file or directory
[exit 0]
```

### sudo -n true (passwordless sudo available?)

```console
$ sudo -n true

[exit 0]
```

### systemd --user (Linux user service)

```console
$ sh -c command -v systemctl >/dev/null 2>&1 && { systemctl --user is-system-running 2>&1 || true; } || echo "no systemctl on PATH"
running
[exit 0]
```

### launchd (macOS user service domain)

```console
$ sh -c command -v launchctl >/dev/null 2>&1 && { launchctl print "gui/$(id -u)" 2>&1 | head -3; } || echo "no launchctl on PATH"
no launchctl on PATH
[exit 0]
```

### user linger / XDG_RUNTIME_DIR

```console
$ sh -c echo "XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-<unset>}"; ls -ld "${XDG_RUNTIME_DIR:-/run/user/$(id -u)}" 2>&1; true
XDG_RUNTIME_DIR=/run/user/1001
drwx------ 4 runner runner 160 Dec 12 18:16 /run/user/1001
[exit 0]
```

### relay HTTPS /healthz

```console
$ curl -fsS --max-time 25 https://tunn.sh/healthz
ok
[exit 0]
```

### relay HTTPS /install.sh (first 8 lines)

```console
$ sh -c curl -fsSL --max-time 25 https://tunn.sh/install.sh | head -8
#!/bin/sh
# tunn.sh installer — pipe me to sh:  curl -fsSL https://tunn.sh/install.sh | sh
set -eu
umask 077
# Install the tunn client at $cache/tunn, then run `tunn install` so you can
# choose what to set up. Best effort: without it the fallback block uses ProxyJump.
ssh_cmd=${TUNN_SSH:-ssh}
cache=${TUNN_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/tunn.sh}
[exit 0]
```

### no managed ssh config exists yet (what a fresh runner looks like)

```console
$ sh -c ls -l "$HOME/.ssh/config" 2>&1; true
ls: cannot access '/home/runner/.ssh/config': No such file or directory
[exit 0]
```

### relay TCP :22 accepts an SSH session (throwaway key: expect a room refusal, not a timeout)

```console
$ sh -c ssh-keygen -t ed25519 -N '' -C throwaway -f /home/runner/work/_temp/throwaway -q; ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /home/runner/work/_temp/throwaway tunn.sh info
Warning: Permanently added 'tunn.sh' (ED25519) to the list of known hosts.
tunn.sh: permission denied (this key is not in a room)
[exit 1]
```

### relay-only jump to an in-room node with a throwaway key (expect publickey refusal)

```console
$ sh -c ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /home/runner/work/_temp/throwaway -J tunn.sh laptop 'hostname'
runner@tunn.sh: Permission denied (publickey).
Connection closed by UNKNOWN port 65535
[exit 255]
```

### pull the relay edge over UDP/QUIC signalling (throwaway key: expect an auth refusal, not a timeout)

```console
$ sh -c ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /home/runner/work/_temp/throwaway -p 443 tunn.sh info
banner exchange: Connection to 149.248.193.152 port 443: invalid format
[exit 255]
```

### relay /dl/linux/amd64 vs the sum /install.sh pins

curl exit: 0
bytes:               14733472
sha256 served:       03a62403eb8e7be90edfe765c743b0488490dab8258583627ce04782acf67ff0
sha256 install.sh:   03a62403eb8e7be90edfe765c743b0488490dab8258583627ce04782acf67ff0
match:               yes
install.sh line:       'linux/amd64') sum=03a62403eb8e7be90edfe765c743b0488490dab8258583627ce04782acf67ff0 ;;

### the served /dl binary runs

```console
$ sh -c chmod +x "/home/runner/work/_temp/dl-tunn" && "/home/runner/work/_temp/dl-tunn" version
tunn linux/amd64 (7717df5b4413)
[exit 0]
```

### install the dialer (curl -fsSL https://tunn.sh/install.sh | sh)

```console
$ sh -c curl -fsSL --max-time 25 https://tunn.sh/install.sh | sh
tunn.sh: fetching tunn client (linux/amd64)
tunn.sh: warning: could not fetch agent skill: exit status 255: runner@tunn.sh: Permission denied (publickey).
✔ installed tunn
  binary       /home/runner/.cache/tunn.sh/tunn (linked ~/.local/bin/tunn)
  ssh config   ~/.ssh/config (Host *.tunn)
  agent skill  skipped (unavailable)
  auto update  enabled
[exit 0]
```

### tunn version

```console
$ /home/runner/.cache/tunn.sh/tunn version
tunn linux/amd64 (7717df5b4413)
[exit 0]
```

### tunn status (installed, not a node)

```console
$ /home/runner/.cache/tunn.sh/tunn status
tunn node: stopped
  mode:    none
  log:     /home/runner/.local/state/tunn.sh/daemon.log
  binary:  /home/runner/.cache/tunn.sh/tunn
web:     not installed
[exit 1]
```

### tunn netcheck (NAT class / mapped endpoint / relay RTT, no membership needed)

```console
$ /home/runner/.cache/tunn.sh/tunn netcheck
nat          cone
stun         tunn.sh:3478 · rtt 47ms (2nd stun.chat.bilibili.com:3478,stun.cloudflare.com:3478)
external     20.64.222.162:12352
hairpin      yes
local        10.1.0.202:56321
             172.17.0.1:56321
relay        tunn.sh · rtt 53ms · region sjc
portal       captive portal detected — sign in at https://tunn.sh/generate_204
note         stun leg tunn.sh:3478 → mapped 20.64.222.162:12352
note         stun leg stun.chat.bilibili.com:3478 → mapped 20.64.222.162:12352
note         stun leg stun.cloudflare.com:3478 → mapped 20.64.222.162:12352
[exit 0]
```

### tunn netcheck --json

```console
$ /home/runner/.cache/tunn.sh/tunn netcheck --json
{"nat":"cone","stun_server":"tunn.sh:3478","stun_secondary":"stun.chat.bilibili.com:3478,stun.cloudflare.com:3478","stun_rtt_ms":42,"external":"20.64.222.162:12353","hairpin":true,"local":[{"type":"host","host":"10.1.0.202","port":35937},{"type":"host","host":"172.17.0.1","port":35937}],"relay":{"host":"tunn.sh","rtt_ms":77,"region":"sjc"},"captive_portal":true,"portal_url":"https://tunn.sh/generate_204","notes":["stun leg tunn.sh:3478 → mapped 20.64.222.162:12353","stun leg stun.chat.bilibili.com:3478 → mapped 20.64.222.162:12353","stun leg stun.cloudflare.com:3478 → mapped 20.64.222.162:12353"]}
[exit 0]
```

### dialer on PATH?

```console
$ sh -c command -v tunn || echo "not on PATH; the installer links \$HOME/.local/bin/tunn -> \$HOME/.cache/tunn.sh/tunn"
/home/runner/.local/bin/tunn
[exit 0]
```

### managed ssh block written by the installer

```console
$ sh -c sed -n "1,60p" "$HOME/.ssh/config" 2>&1; true
# >>> tunn.sh connect (managed) >>>
Host tunn.sh
  ProxyCommand ~/.local/bin/tunn dial -- %h %p
Host *.tunn
  ProxyCommand ~/.local/bin/tunn dial -- %h %p
  ServerAliveInterval 0
# <<< tunn.sh connect (managed) <<<
[exit 0]
```

### does the dialer install register a user service?

```console
$ sh -c systemctl --user list-units --type=service 2>/dev/null | grep -i tunn || launchctl list 2>/dev/null | grep -i tunn || echo "no tunn user service registered by the dialer install (a dialer is not a node)"
no tunn user service registered by the dialer install (a dialer is not a node)
[exit 0]
```
```

### macos-latest (`macos26` 20261207.0551.1, ARM64, user `runner`)

```text
### run context

Darwin 25.6.0 arm64 · runner macOS/ARM64 · image macos26 20261207.0551.1 · phase D · sleep 0s · client advertised by the relay will be darwin/arm64

### id

```console
$ id
uid=501(runner) gid=20(staff) groups=20(staff),12(everyone),61(localaccounts),79(_appserverusr),80(admin),81(_appserveradm),264(_webdeveloper),701(com.apple.sharepoint.group.1),33(_appstore),98(_lpadmin),100(_lpoperator),204(_developer),250(_analyticsusers),395(com.apple.access_ftp),398(com.apple.access_screensharing),399(com.apple.access_ssh),400(com.apple.access_remote_ae)
[exit 0]
```

### /dev/net/tun and /dev/tun* (Linux TUN; macOS has no /dev/tun*)

```console
$ sh -c ls -l /dev/net/tun 2>&1; ls -l /dev/tun* 2>&1; true
ls: /dev/net/tun: No such file or directory
ls: /dev/tun*: No such file or directory
[exit 0]
```

### sudo -n true (passwordless sudo available?)

```console
$ sudo -n true

[exit 0]
```

### systemd --user (Linux user service)

```console
$ sh -c command -v systemctl >/dev/null 2>&1 && { systemctl --user is-system-running 2>&1 || true; } || echo "no systemctl on PATH"
no systemctl on PATH
[exit 0]
```

### launchd (macOS user service domain)

```console
$ sh -c command -v launchctl >/dev/null 2>&1 && { launchctl print "gui/$(id -u)" 2>&1 | head -3; } || echo "no launchctl on PATH"
gui/501 = {
	type = login
	handle = 100002
[exit 0]
```

### user linger / XDG_RUNTIME_DIR

```console
$ sh -c echo "XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-<unset>}"; ls -ld "${XDG_RUNTIME_DIR:-/run/user/$(id -u)}" 2>&1; true
XDG_RUNTIME_DIR=<unset>
ls: /run/user/501: No such file or directory
[exit 0]
```

### relay HTTPS /healthz

```console
$ curl -fsS --max-time 25 https://tunn.sh/healthz
ok
[exit 0]
```

### relay HTTPS /install.sh (first 8 lines)

```console
$ sh -c curl -fsSL --max-time 25 https://tunn.sh/install.sh | head -8
#!/bin/sh
# tunn.sh installer — pipe me to sh:  curl -fsSL https://tunn.sh/install.sh | sh
set -eu
umask 077
# Install the tunn client at $cache/tunn, then run `tunn install` so you can
# choose what to set up. Best effort: without it the fallback block uses ProxyJump.
ssh_cmd=${TUNN_SSH:-ssh}
cache=${TUNN_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/tunn.sh}
[exit 0]
```

### no managed ssh config exists yet (what a fresh runner looks like)

```console
$ sh -c ls -l "$HOME/.ssh/config" 2>&1; true
ls: /Users/runner/.ssh/config: No such file or directory
[exit 0]
```

### relay TCP :22 accepts an SSH session (throwaway key: expect a room refusal, not a timeout)

```console
$ sh -c ssh-keygen -t ed25519 -N '' -C throwaway -f /Users/runner/work/_temp/throwaway -q; ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /Users/runner/work/_temp/throwaway tunn.sh info
Warning: Permanently added 'tunn.sh' (ED25519) to the list of known hosts.
tunn.sh: permission denied (this key is not in a room)
[exit 1]
```

### relay-only jump to an in-room node with a throwaway key (expect publickey refusal)

```console
$ sh -c ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /Users/runner/work/_temp/throwaway -J tunn.sh laptop 'hostname'
runner@tunn.sh: Permission denied (publickey).
Connection closed by UNKNOWN port 65535
[exit 255]
```

### pull the relay edge over UDP/QUIC signalling (throwaway key: expect an auth refusal, not a timeout)

```console
$ sh -c ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /Users/runner/work/_temp/throwaway -p 443 tunn.sh info
banner exchange: Connection to 149.248.193.152 port 443: invalid format
[exit 255]
```

### relay /dl/darwin/arm64 vs the sum /install.sh pins

curl exit: 0
bytes:               14032064
sha256 served:       64e9f4fbe2fea2bb7ed00508a9fb8bd307a0d4f06483db4ebbe0ee90d82ba44e
sha256 install.sh:   64e9f4fbe2fea2bb7ed00508a9fb8bd307a0d4f06483db4ebbe0ee90d82ba44e
match:               yes
install.sh line:       'darwin/arm64') sum=64e9f4fbe2fea2bb7ed00508a9fb8bd307a0d4f06483db4ebbe0ee90d82ba44e ;;

### the served /dl binary runs

```console
$ sh -c chmod +x "/Users/runner/work/_temp/dl-tunn" && "/Users/runner/work/_temp/dl-tunn" version
tunn darwin/arm64 (7717df5b4413)
[exit 0]
```

### install the dialer (curl -fsSL https://tunn.sh/install.sh | sh)

```console
$ sh -c curl -fsSL --max-time 25 https://tunn.sh/install.sh | sh
tunn.sh: fetching tunn client (darwin/arm64)
tunn.sh: warning: could not fetch agent skill: exit status 255: runner@tunn.sh: Permission denied (publickey).
✔ installed tunn
  binary       /Users/runner/.cache/tunn.sh/tunn (linked ~/.local/bin/tunn)
  ssh config   ~/.ssh/config (Host *.tunn)
  agent skill  skipped (unavailable)
  auto update  enabled
[exit 0]
```

### tunn version

```console
$ /Users/runner/.cache/tunn.sh/tunn version
tunn darwin/arm64 (7717df5b4413)
[exit 0]
```

### tunn status (installed, not a node)

```console
$ /Users/runner/.cache/tunn.sh/tunn status
tunn node: stopped
  mode:    none
  log:     /Users/runner/.local/state/tunn.sh/daemon.log
  binary:  /Users/runner/.cache/tunn.sh/tunn
web:     not installed
[exit 1]
```

### tunn netcheck (NAT class / mapped endpoint / relay RTT, no membership needed)

```console
$ /Users/runner/.cache/tunn.sh/tunn netcheck
nat          cone
stun         tunn.sh:3478 · rtt 110ms (2nd stun.chat.bilibili.com:3478,stun.cloudflare.com:3478)
external     13.105.117.154:37736
hairpin      no
local        192.168.64.8:64729
relay        tunn.sh · rtt 43ms · region sjc
portal       captive portal detected — sign in at https://tunn.sh/generate_204
note         stun leg tunn.sh:3478 → mapped 13.105.117.154:37736
note         stun leg stun.chat.bilibili.com:3478 → mapped 13.105.117.154:37736
note         stun leg stun.cloudflare.com:3478 → mapped 13.105.117.154:37736
[exit 0]
```

### tunn netcheck --json

```console
$ /Users/runner/.cache/tunn.sh/tunn netcheck --json
{"nat":"cone","stun_server":"tunn.sh:3478","stun_secondary":"stun.chat.bilibili.com:3478,stun.cloudflare.com:3478","stun_rtt_ms":98,"external":"13.105.117.154:37440","hairpin":false,"local":[{"type":"host","host":"192.168.64.8","port":51387}],"relay":{"host":"tunn.sh","rtt_ms":46,"region":"sjc"},"captive_portal":true,"portal_url":"https://tunn.sh/generate_204","notes":["stun leg tunn.sh:3478 → mapped 13.105.117.154:37440","stun leg stun.chat.bilibili.com:3478 → mapped 13.105.117.154:37440","stun leg stun.cloudflare.com:3478 → mapped 13.105.117.154:37440"]}
[exit 0]
```

### dialer on PATH?

```console
$ sh -c command -v tunn || echo "not on PATH; the installer links \$HOME/.local/bin/tunn -> \$HOME/.cache/tunn.sh/tunn"
/Users/runner/.local/bin/tunn
[exit 0]
```

### managed ssh block written by the installer

```console
$ sh -c sed -n "1,60p" "$HOME/.ssh/config" 2>&1; true
# >>> tunn.sh connect (managed) >>>
Host tunn.sh
  ProxyCommand ~/.local/bin/tunn dial -- %h %p
Host *.tunn
  ProxyCommand ~/.local/bin/tunn dial -- %h %p
  ServerAliveInterval 0
# <<< tunn.sh connect (managed) <<<
[exit 0]
```

### does the dialer install register a user service?

```console
$ sh -c systemctl --user list-units --type=service 2>/dev/null | grep -i tunn || launchctl list 2>/dev/null | grep -i tunn || echo "no tunn user service registered by the dialer install (a dialer is not a node)"
no tunn user service registered by the dialer install (a dialer is not a node)
[exit 0]
```

===== evidence (/tmp/tunn-probe-evidence.md) =====

### run context

Darwin 25.6.0 arm64 · runner macOS/ARM64 · image macos26 20261207.0551.1 · phase D · sleep 0s · client advertised by the relay will be darwin/arm64

### id

```console
$ id
uid=501(runner) gid=20(staff) groups=20(staff),12(everyone),61(localaccounts),79(_appserverusr),80(admin),81(_appserveradm),264(_webdeveloper),701(com.apple.sharepoint.group.1),33(_appstore),98(_lpadmin),100(_lpoperator),204(_developer),250(_analyticsusers),395(com.apple.access_ftp),398(com.apple.access_screensharing),399(com.apple.access_ssh),400(com.apple.access_remote_ae)
[exit 0]
```

### /dev/net/tun and /dev/tun* (Linux TUN; macOS has no /dev/tun*)

```console
$ sh -c ls -l /dev/net/tun 2>&1; ls -l /dev/tun* 2>&1; true
ls: /dev/net/tun: No such file or directory
ls: /dev/tun*: No such file or directory
[exit 0]
```

### sudo -n true (passwordless sudo available?)

```console
$ sudo -n true

[exit 0]
```

### systemd --user (Linux user service)

```console
$ sh -c command -v systemctl >/dev/null 2>&1 && { systemctl --user is-system-running 2>&1 || true; } || echo "no systemctl on PATH"
no systemctl on PATH
[exit 0]
```

### launchd (macOS user service domain)

```console
$ sh -c command -v launchctl >/dev/null 2>&1 && { launchctl print "gui/$(id -u)" 2>&1 | head -3; } || echo "no launchctl on PATH"
gui/501 = {
	type = login
	handle = 100002
[exit 0]
```

### user linger / XDG_RUNTIME_DIR

```console
$ sh -c echo "XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-<unset>}"; ls -ld "${XDG_RUNTIME_DIR:-/run/user/$(id -u)}" 2>&1; true
XDG_RUNTIME_DIR=<unset>
ls: /run/user/501: No such file or directory
[exit 0]
```

### relay HTTPS /healthz

```console
$ curl -fsS --max-time 25 https://tunn.sh/healthz
ok
[exit 0]
```

### relay HTTPS /install.sh (first 8 lines)

```console
$ sh -c curl -fsSL --max-time 25 https://tunn.sh/install.sh | head -8
#!/bin/sh
# tunn.sh installer — pipe me to sh:  curl -fsSL https://tunn.sh/install.sh | sh
set -eu
umask 077
# Install the tunn client at $cache/tunn, then run `tunn install` so you can
# choose what to set up. Best effort: without it the fallback block uses ProxyJump.
ssh_cmd=${TUNN_SSH:-ssh}
cache=${TUNN_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/tunn.sh}
[exit 0]
```

### no managed ssh config exists yet (what a fresh runner looks like)

```console
$ sh -c ls -l "$HOME/.ssh/config" 2>&1; true
ls: /Users/runner/.ssh/config: No such file or directory
[exit 0]
```

### relay TCP :22 accepts an SSH session (throwaway key: expect a room refusal, not a timeout)

```console
$ sh -c ssh-keygen -t ed25519 -N '' -C throwaway -f /Users/runner/work/_temp/throwaway -q; ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /Users/runner/work/_temp/throwaway tunn.sh info
Warning: Permanently added 'tunn.sh' (ED25519) to the list of known hosts.
tunn.sh: permission denied (this key is not in a room)
[exit 1]
```

### relay-only jump to an in-room node with a throwaway key (expect publickey refusal)

```console
$ sh -c ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /Users/runner/work/_temp/throwaway -J tunn.sh laptop 'hostname'
runner@tunn.sh: Permission denied (publickey).
Connection closed by UNKNOWN port 65535
[exit 255]
```

### pull the relay edge over UDP/QUIC signalling (throwaway key: expect an auth refusal, not a timeout)

```console
$ sh -c ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /Users/runner/work/_temp/throwaway -p 443 tunn.sh info
banner exchange: Connection to 149.248.193.152 port 443: invalid format
[exit 255]
```

### relay /dl/darwin/arm64 vs the sum /install.sh pins

curl exit: 0
bytes:               14032064
sha256 served:       64e9f4fbe2fea2bb7ed00508a9fb8bd307a0d4f06483db4ebbe0ee90d82ba44e
sha256 install.sh:   64e9f4fbe2fea2bb7ed00508a9fb8bd307a0d4f06483db4ebbe0ee90d82ba44e
match:               yes
install.sh line:       'darwin/arm64') sum=64e9f4fbe2fea2bb7ed00508a9fb8bd307a0d4f06483db4ebbe0ee90d82ba44e ;;

### the served /dl binary runs

```console
$ sh -c chmod +x "/Users/runner/work/_temp/dl-tunn" && "/Users/runner/work/_temp/dl-tunn" version
tunn darwin/arm64 (7717df5b4413)
[exit 0]
```

### install the dialer (curl -fsSL https://tunn.sh/install.sh | sh)

```console
$ sh -c curl -fsSL --max-time 25 https://tunn.sh/install.sh | sh
tunn.sh: fetching tunn client (darwin/arm64)
tunn.sh: warning: could not fetch agent skill: exit status 255: runner@tunn.sh: Permission denied (publickey).
✔ installed tunn
  binary       /Users/runner/.cache/tunn.sh/tunn (linked ~/.local/bin/tunn)
  ssh config   ~/.ssh/config (Host *.tunn)
  agent skill  skipped (unavailable)
  auto update  enabled
[exit 0]
```

### tunn version

```console
$ /Users/runner/.cache/tunn.sh/tunn version
tunn darwin/arm64 (7717df5b4413)
[exit 0]
```

### tunn status (installed, not a node)

```console
$ /Users/runner/.cache/tunn.sh/tunn status
tunn node: stopped
  mode:    none
  log:     /Users/runner/.local/state/tunn.sh/daemon.log
  binary:  /Users/runner/.cache/tunn.sh/tunn
web:     not installed
[exit 1]
```

### tunn netcheck (NAT class / mapped endpoint / relay RTT, no membership needed)

```console
$ /Users/runner/.cache/tunn.sh/tunn netcheck
nat          cone
stun         tunn.sh:3478 · rtt 110ms (2nd stun.chat.bilibili.com:3478,stun.cloudflare.com:3478)
external     13.105.117.154:37736
hairpin      no
local        192.168.64.8:64729
relay        tunn.sh · rtt 43ms · region sjc
portal       captive portal detected — sign in at https://tunn.sh/generate_204
note         stun leg tunn.sh:3478 → mapped 13.105.117.154:37736
note         stun leg stun.chat.bilibili.com:3478 → mapped 13.105.117.154:37736
note         stun leg stun.cloudflare.com:3478 → mapped 13.105.117.154:37736
[exit 0]
```

### tunn netcheck --json

```console
$ /Users/runner/.cache/tunn.sh/tunn netcheck --json
{"nat":"cone","stun_server":"tunn.sh:3478","stun_secondary":"stun.chat.bilibili.com:3478,stun.cloudflare.com:3478","stun_rtt_ms":98,"external":"13.105.117.154:37440","hairpin":false,"local":[{"type":"host","host":"192.168.64.8","port":51387}],"relay":{"host":"tunn.sh","rtt_ms":46,"region":"sjc"},"captive_portal":true,"portal_url":"https://tunn.sh/generate_204","notes":["stun leg tunn.sh:3478 → mapped 13.105.117.154:37440","stun leg stun.chat.bilibili.com:3478 → mapped 13.105.117.154:37440","stun leg stun.cloudflare.com:3478 → mapped 13.105.117.154:37440"]}
[exit 0]
```

### dialer on PATH?

```console
$ sh -c command -v tunn || echo "not on PATH; the installer links \$HOME/.local/bin/tunn -> \$HOME/.cache/tunn.sh/tunn"
/Users/runner/.local/bin/tunn
[exit 0]
```

### managed ssh block written by the installer

```console
$ sh -c sed -n "1,60p" "$HOME/.ssh/config" 2>&1; true
# >>> tunn.sh connect (managed) >>>
Host tunn.sh
  ProxyCommand ~/.local/bin/tunn dial -- %h %p
Host *.tunn
  ProxyCommand ~/.local/bin/tunn dial -- %h %p
  ServerAliveInterval 0
# <<< tunn.sh connect (managed) <<<
[exit 0]
```

### does the dialer install register a user service?

```console
$ sh -c systemctl --user list-units --type=service 2>/dev/null | grep -i tunn || launchctl list 2>/dev/null | grep -i tunn || echo "no tunn user service registered by the dialer install (a dialer is not a node)"
no tunn user service registered by the dialer install (a dialer is not a node)
[exit 0]
```
```

---

## phase A — relay-only reach to the room from a runner, no dialer install

The runner holds the probe room key from the repository secret
`TUNN_CI_KEY_B64` (fingerprint `SHA256:90loyMQhtIhQJZWqOjN6Wx39kR7H77CNqihrPzHaoRI`,
comment `ci-runner`). That key is NOT yet a room member — the room TUI
authorization is the outstanding human step — so the probe path runs end to
end and stops exactly at the room door. That is the point of this pair of runs.

### ubuntu-latest

```text
### run context

Linux 7.0.0-1018-aws x86_64 · runner Linux/X64 · image ubuntu26 20261129.15.1 · phase A · sleep 0s · client advertised by the relay will be linux/amd64

### id

```console
$ id
uid=1001(runner) gid=1001(runner) groups=1001(runner),4(adm),100(users),111(docker),999(systemd-journal)
[exit 0]
```

### /dev/net/tun and /dev/tun* (Linux TUN; macOS has no /dev/tun*)

```console
$ sh -c ls -l /dev/net/tun 2>&1; ls -l /dev/tun* 2>&1; true
crw-rw-rw- 1 root root 10, 200 Dec 12 18:15 /dev/net/tun
ls: cannot access '/dev/tun*': No such file or directory
[exit 0]
```

### sudo -n true (passwordless sudo available?)

```console
$ sudo -n true

[exit 0]
```

### systemd --user (Linux user service)

```console
$ sh -c command -v systemctl >/dev/null 2>&1 && { systemctl --user is-system-running 2>&1 || true; } || echo "no systemctl on PATH"
running
[exit 0]
```

### launchd (macOS user service domain)

```console
$ sh -c command -v launchctl >/dev/null 2>&1 && { launchctl print "gui/$(id -u)" 2>&1 | head -3; } || echo "no launchctl on PATH"
no launchctl on PATH
[exit 0]
```

### user linger / XDG_RUNTIME_DIR

```console
$ sh -c echo "XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-<unset>}"; ls -ld "${XDG_RUNTIME_DIR:-/run/user/$(id -u)}" 2>&1; true
XDG_RUNTIME_DIR=/run/user/1001
drwx------ 4 runner runner 160 Dec 12 18:15 /run/user/1001
[exit 0]
```

### no dialer present on this runner?

```console
$ sh -c command -v tunn || echo "no tunn binary on PATH (phase A installs nothing)"; ls "$HOME/.cache/tunn.sh/tunn" 2>&1 || true
no tunn binary on PATH (phase A installs nothing)
ls: cannot access '/home/runner/.cache/tunn.sh/tunn': No such file or directory
[exit 0]
```

### no managed ssh config (a fresh runner has none)

```console
$ sh -c ls -l "$HOME/.ssh/config" 2>&1; true
ls: cannot access '/home/runner/.ssh/config': No such file or directory
[exit 0]
```

### fingerprint of the injected room key

```console
$ ssh-keygen -lf /home/runner/work/_temp/tunn-ci-id_ed25519
256 SHA256:90loyMQhtIhQJZWqOjN6Wx39kR7H77CNqihrPzHaoRI ci-runner (ED25519)
[exit 0]
```

### room info over the relay, OpenSSH only

```console
$ ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /home/runner/work/_temp/tunn-ci-id_ed25519 tunn.sh info
Warning: Permanently added 'tunn.sh' (ED25519) to the list of known hosts.
tunn.sh: permission denied (this key is not in a room)
[exit 1]
```

### room info --json over the relay

```console
$ ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /home/runner/work/_temp/tunn-ci-id_ed25519 tunn.sh info --json
tunn.sh: permission denied (this key is not in a room)
[exit 1]
```

### run a command on an in-room node over the relay-only -J path

```console
$ ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /home/runner/work/_temp/tunn-ci-id_ed25519 -J tunn.sh laptop hostname; id; uname -srm
runner@tunn.sh: Permission denied (publickey).
Connection closed by UNKNOWN port 65535
[exit 255]
```

### the card's literal command `ssh -J tunn.sh info`

With -J, OpenSSH parses `info` as the TARGET host, not as a relay-side
command, so it resolves a node named `info`. The relay-side command is
`ssh tunn.sh info` (no -J); both forms are exercised above.

### card's literal form, for the record

```console
$ ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /home/runner/work/_temp/tunn-ci-id_ed25519 -J tunn.sh info
Pseudo-terminal will not be allocated because stdin is not a terminal.
runner@tunn.sh: Permission denied (publickey).
Connection closed by UNKNOWN port 65535
[exit 255]
```

===== evidence (/tmp/tunn-probe-evidence.md) =====

### run context

Linux 7.0.0-1018-aws x86_64 · runner Linux/X64 · image ubuntu26 20261129.15.1 · phase A · sleep 0s · client advertised by the relay will be linux/amd64

### id

```console
$ id
uid=1001(runner) gid=1001(runner) groups=1001(runner),4(adm),100(users),111(docker),999(systemd-journal)
[exit 0]
```

### /dev/net/tun and /dev/tun* (Linux TUN; macOS has no /dev/tun*)

```console
$ sh -c ls -l /dev/net/tun 2>&1; ls -l /dev/tun* 2>&1; true
crw-rw-rw- 1 root root 10, 200 Dec 12 18:15 /dev/net/tun
ls: cannot access '/dev/tun*': No such file or directory
[exit 0]
```

### sudo -n true (passwordless sudo available?)

```console
$ sudo -n true

[exit 0]
```

### systemd --user (Linux user service)

```console
$ sh -c command -v systemctl >/dev/null 2>&1 && { systemctl --user is-system-running 2>&1 || true; } || echo "no systemctl on PATH"
running
[exit 0]
```

### launchd (macOS user service domain)

```console
$ sh -c command -v launchctl >/dev/null 2>&1 && { launchctl print "gui/$(id -u)" 2>&1 | head -3; } || echo "no launchctl on PATH"
no launchctl on PATH
[exit 0]
```

### user linger / XDG_RUNTIME_DIR

```console
$ sh -c echo "XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-<unset>}"; ls -ld "${XDG_RUNTIME_DIR:-/run/user/$(id -u)}" 2>&1; true
XDG_RUNTIME_DIR=/run/user/1001
drwx------ 4 runner runner 160 Dec 12 18:15 /run/user/1001
[exit 0]
```

### no dialer present on this runner?

```console
$ sh -c command -v tunn || echo "no tunn binary on PATH (phase A installs nothing)"; ls "$HOME/.cache/tunn.sh/tunn" 2>&1 || true
no tunn binary on PATH (phase A installs nothing)
ls: cannot access '/home/runner/.cache/tunn.sh/tunn': No such file or directory
[exit 0]
```

### no managed ssh config (a fresh runner has none)

```console
$ sh -c ls -l "$HOME/.ssh/config" 2>&1; true
ls: cannot access '/home/runner/.ssh/config': No such file or directory
[exit 0]
```

### fingerprint of the injected room key

```console
$ ssh-keygen -lf /home/runner/work/_temp/tunn-ci-id_ed25519
256 SHA256:90loyMQhtIhQJZWqOjN6Wx39kR7H77CNqihrPzHaoRI ci-runner (ED25519)
[exit 0]
```

### room info over the relay, OpenSSH only

```console
$ ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /home/runner/work/_temp/tunn-ci-id_ed25519 tunn.sh info
Warning: Permanently added 'tunn.sh' (ED25519) to the list of known hosts.
tunn.sh: permission denied (this key is not in a room)
[exit 1]
```

### room info --json over the relay

```console
$ ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /home/runner/work/_temp/tunn-ci-id_ed25519 tunn.sh info --json
tunn.sh: permission denied (this key is not in a room)
[exit 1]
```

### run a command on an in-room node over the relay-only -J path

```console
$ ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /home/runner/work/_temp/tunn-ci-id_ed25519 -J tunn.sh laptop hostname; id; uname -srm
runner@tunn.sh: Permission denied (publickey).
Connection closed by UNKNOWN port 65535
[exit 255]
```

### the card's literal command `ssh -J tunn.sh info`

With -J, OpenSSH parses `info` as the TARGET host, not as a relay-side
command, so it resolves a node named `info`. The relay-side command is
`ssh tunn.sh info` (no -J); both forms are exercised above.

### card's literal form, for the record

```console
$ ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /home/runner/work/_temp/tunn-ci-id_ed25519 -J tunn.sh info
Pseudo-terminal will not be allocated because stdin is not a terminal.
runner@tunn.sh: Permission denied (publickey).
Connection closed by UNKNOWN port 65535
[exit 255]
```
```

### macos-latest

```text
### run context

Darwin 25.6.0 arm64 · runner macOS/ARM64 · image macos26 20261207.0551.1 · phase A · sleep 0s · client advertised by the relay will be darwin/arm64

### id

```console
$ id
uid=501(runner) gid=20(staff) groups=20(staff),12(everyone),61(localaccounts),79(_appserverusr),80(admin),81(_appserveradm),264(_webdeveloper),701(com.apple.sharepoint.group.1),33(_appstore),98(_lpadmin),100(_lpoperator),204(_developer),250(_analyticsusers),395(com.apple.access_ftp),398(com.apple.access_screensharing),399(com.apple.access_ssh),400(com.apple.access_remote_ae)
[exit 0]
```

### /dev/net/tun and /dev/tun* (Linux TUN; macOS has no /dev/tun*)

```console
$ sh -c ls -l /dev/net/tun 2>&1; ls -l /dev/tun* 2>&1; true
ls: /dev/net/tun: No such file or directory
ls: /dev/tun*: No such file or directory
[exit 0]
```

### sudo -n true (passwordless sudo available?)

```console
$ sudo -n true

[exit 0]
```

### systemd --user (Linux user service)

```console
$ sh -c command -v systemctl >/dev/null 2>&1 && { systemctl --user is-system-running 2>&1 || true; } || echo "no systemctl on PATH"
no systemctl on PATH
[exit 0]
```

### launchd (macOS user service domain)

```console
$ sh -c command -v launchctl >/dev/null 2>&1 && { launchctl print "gui/$(id -u)" 2>&1 | head -3; } || echo "no launchctl on PATH"
gui/501 = {
	type = login
	handle = 100002
[exit 0]
```

### user linger / XDG_RUNTIME_DIR

```console
$ sh -c echo "XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-<unset>}"; ls -ld "${XDG_RUNTIME_DIR:-/run/user/$(id -u)}" 2>&1; true
XDG_RUNTIME_DIR=<unset>
ls: /run/user/501: No such file or directory
[exit 0]
```

### no dialer present on this runner?

```console
$ sh -c command -v tunn || echo "no tunn binary on PATH (phase A installs nothing)"; ls "$HOME/.cache/tunn.sh/tunn" 2>&1 || true
no tunn binary on PATH (phase A installs nothing)
ls: /Users/runner/.cache/tunn.sh/tunn: No such file or directory
[exit 0]
```

### no managed ssh config (a fresh runner has none)

```console
$ sh -c ls -l "$HOME/.ssh/config" 2>&1; true
ls: /Users/runner/.ssh/config: No such file or directory
[exit 0]
```

### fingerprint of the injected room key

```console
$ ssh-keygen -lf /Users/runner/work/_temp/tunn-ci-id_ed25519
256 SHA256:90loyMQhtIhQJZWqOjN6Wx39kR7H77CNqihrPzHaoRI ci-runner (ED25519)
[exit 0]
```

### room info over the relay, OpenSSH only

```console
$ ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /Users/runner/work/_temp/tunn-ci-id_ed25519 tunn.sh info
Warning: Permanently added 'tunn.sh' (ED25519) to the list of known hosts.
tunn.sh: permission denied (this key is not in a room)
[exit 1]
```

### room info --json over the relay

```console
$ ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /Users/runner/work/_temp/tunn-ci-id_ed25519 tunn.sh info --json
tunn.sh: permission denied (this key is not in a room)
[exit 1]
```

### run a command on an in-room node over the relay-only -J path

```console
$ ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /Users/runner/work/_temp/tunn-ci-id_ed25519 -J tunn.sh laptop hostname; id; uname -srm
runner@tunn.sh: Permission denied (publickey).
Connection closed by UNKNOWN port 65535
[exit 255]
```

### the card's literal command `ssh -J tunn.sh info`

With -J, OpenSSH parses `info` as the TARGET host, not as a relay-side
command, so it resolves a node named `info`. The relay-side command is
`ssh tunn.sh info` (no -J); both forms are exercised above.

### card's literal form, for the record

```console
$ ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /Users/runner/work/_temp/tunn-ci-id_ed25519 -J tunn.sh info
Pseudo-terminal will not be allocated because stdin is not a terminal.
runner@tunn.sh: Permission denied (publickey).
Connection closed by UNKNOWN port 65535
[exit 255]
```

===== evidence (/tmp/tunn-probe-evidence.md) =====

### run context

Darwin 25.6.0 arm64 · runner macOS/ARM64 · image macos26 20261207.0551.1 · phase A · sleep 0s · client advertised by the relay will be darwin/arm64

### id

```console
$ id
uid=501(runner) gid=20(staff) groups=20(staff),12(everyone),61(localaccounts),79(_appserverusr),80(admin),81(_appserveradm),264(_webdeveloper),701(com.apple.sharepoint.group.1),33(_appstore),98(_lpadmin),100(_lpoperator),204(_developer),250(_analyticsusers),395(com.apple.access_ftp),398(com.apple.access_screensharing),399(com.apple.access_ssh),400(com.apple.access_remote_ae)
[exit 0]
```

### /dev/net/tun and /dev/tun* (Linux TUN; macOS has no /dev/tun*)

```console
$ sh -c ls -l /dev/net/tun 2>&1; ls -l /dev/tun* 2>&1; true
ls: /dev/net/tun: No such file or directory
ls: /dev/tun*: No such file or directory
[exit 0]
```

### sudo -n true (passwordless sudo available?)

```console
$ sudo -n true

[exit 0]
```

### systemd --user (Linux user service)

```console
$ sh -c command -v systemctl >/dev/null 2>&1 && { systemctl --user is-system-running 2>&1 || true; } || echo "no systemctl on PATH"
no systemctl on PATH
[exit 0]
```

### launchd (macOS user service domain)

```console
$ sh -c command -v launchctl >/dev/null 2>&1 && { launchctl print "gui/$(id -u)" 2>&1 | head -3; } || echo "no launchctl on PATH"
gui/501 = {
	type = login
	handle = 100002
[exit 0]
```

### user linger / XDG_RUNTIME_DIR

```console
$ sh -c echo "XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-<unset>}"; ls -ld "${XDG_RUNTIME_DIR:-/run/user/$(id -u)}" 2>&1; true
XDG_RUNTIME_DIR=<unset>
ls: /run/user/501: No such file or directory
[exit 0]
```

### no dialer present on this runner?

```console
$ sh -c command -v tunn || echo "no tunn binary on PATH (phase A installs nothing)"; ls "$HOME/.cache/tunn.sh/tunn" 2>&1 || true
no tunn binary on PATH (phase A installs nothing)
ls: /Users/runner/.cache/tunn.sh/tunn: No such file or directory
[exit 0]
```

### no managed ssh config (a fresh runner has none)

```console
$ sh -c ls -l "$HOME/.ssh/config" 2>&1; true
ls: /Users/runner/.ssh/config: No such file or directory
[exit 0]
```

### fingerprint of the injected room key

```console
$ ssh-keygen -lf /Users/runner/work/_temp/tunn-ci-id_ed25519
256 SHA256:90loyMQhtIhQJZWqOjN6Wx39kR7H77CNqihrPzHaoRI ci-runner (ED25519)
[exit 0]
```

### room info over the relay, OpenSSH only

```console
$ ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /Users/runner/work/_temp/tunn-ci-id_ed25519 tunn.sh info
Warning: Permanently added 'tunn.sh' (ED25519) to the list of known hosts.
tunn.sh: permission denied (this key is not in a room)
[exit 1]
```

### room info --json over the relay

```console
$ ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /Users/runner/work/_temp/tunn-ci-id_ed25519 tunn.sh info --json
tunn.sh: permission denied (this key is not in a room)
[exit 1]
```

### run a command on an in-room node over the relay-only -J path

```console
$ ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /Users/runner/work/_temp/tunn-ci-id_ed25519 -J tunn.sh laptop hostname; id; uname -srm
runner@tunn.sh: Permission denied (publickey).
Connection closed by UNKNOWN port 65535
[exit 255]
```

### the card's literal command `ssh -J tunn.sh info`

With -J, OpenSSH parses `info` as the TARGET host, not as a relay-side
command, so it resolves a node named `info`. The relay-side command is
`ssh tunn.sh info` (no -J); both forms are exercised above.

### card's literal form, for the record

```console
$ ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 -o IdentitiesOnly=yes -i /Users/runner/work/_temp/tunn-ci-id_ed25519 -J tunn.sh info
Pseudo-terminal will not be allocated because stdin is not a terminal.
runner@tunn.sh: Permission denied (publickey).
Connection closed by UNKNOWN port 65535
[exit 255]
```
```

---

## phase C — the reuse path: rejoin with the key restored and NO invite code

### ubuntu-latest

```text
### run context

Linux 7.0.0-1020-azure x86_64 · runner Linux/X64 · image ubuntu26 20261129.15.1 · phase C · sleep 0s · client advertised by the relay will be linux/amd64

### id

```console
$ id
uid=1001(runner) gid=1001(runner) groups=1001(runner),4(adm),100(users),112(docker),999(systemd-journal)
[exit 0]
```

### /dev/net/tun and /dev/tun* (Linux TUN; macOS has no /dev/tun*)

```console
$ sh -c ls -l /dev/net/tun 2>&1; ls -l /dev/tun* 2>&1; true
crw-rw-rw- 1 root root 10, 200 Dec 12 18:17 /dev/net/tun
ls: cannot access '/dev/tun*': No such file or directory
[exit 0]
```

### sudo -n true (passwordless sudo available?)

```console
$ sudo -n true

[exit 0]
```

### systemd --user (Linux user service)

```console
$ sh -c command -v systemctl >/dev/null 2>&1 && { systemctl --user is-system-running 2>&1 || true; } || echo "no systemctl on PATH"
running
[exit 0]
```

### launchd (macOS user service domain)

```console
$ sh -c command -v launchctl >/dev/null 2>&1 && { launchctl print "gui/$(id -u)" 2>&1 | head -3; } || echo "no launchctl on PATH"
no launchctl on PATH
[exit 0]
```

### user linger / XDG_RUNTIME_DIR

```console
$ sh -c echo "XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-<unset>}"; ls -ld "${XDG_RUNTIME_DIR:-/run/user/$(id -u)}" 2>&1; true
XDG_RUNTIME_DIR=/run/user/1001
drwx------ 4 runner runner 160 Dec 12 18:17 /run/user/1001
[exit 0]
```

### no node state secret

TUNN_CI_NODE_STATE_B64 is unset: only the key identity is being restored.

### fingerprint of the injected room key

```console
$ ssh-keygen -lf /home/runner/work/_temp/tunn-ci-id_ed25519
256 SHA256:90loyMQhtIhQJZWqOjN6Wx39kR7H77CNqihrPzHaoRI ci-runner (ED25519)
[exit 0]
```

### restored identity fingerprint

```console
$ ssh-keygen -lf /home/runner/.ssh/id_ed25519
256 SHA256:90loyMQhtIhQJZWqOjN6Wx39kR7H77CNqihrPzHaoRI ci-runner (ED25519)
[exit 0]
```

### install the dialer

```console
$ sh -c curl -fsSL --max-time 25 https://tunn.sh/install.sh | sh
tunn.sh: fetching tunn client (linux/amd64)
tunn.sh: warning: could not fetch agent skill: exit status 255: Host key verification failed.
✔ installed tunn
  binary       /home/runner/.cache/tunn.sh/tunn (linked ~/.local/bin/tunn)
  ssh config   ~/.ssh/config (Host *.tunn)
  agent skill  skipped (unavailable)
  auto update  enabled
[exit 0]
```

### rejoin WITHOUT a code (`ssh tunn.sh connect | sh`: a machine the room already authorized)

```console
$ sh -c ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 tunn.sh connect | sh
Warning: Permanently added 'tunn.sh' (ED25519) to the list of known hosts.
tunn.sh: this machine's SSH key is not authorized as a node.
Authorize it from the room's TUI (a device key, ssh tunn.sh, [1] nodes → a):

  ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIN4XwghqNFE5Pwq6cbXrPIwgjobKViqzMr2zehzF3kQW

Or join with an invite code minted there ([1] nodes → i):

  ssh tunn.sh connect --code <code> | sh
[exit 1]
```

### tunn status on the runner

```console
$ /home/runner/.cache/tunn.sh/tunn status
tunn node: stopped
  mode:    none
  log:     /home/runner/.local/state/tunn.sh/daemon.log
  binary:  /home/runner/.cache/tunn.sh/tunn
web:     not installed
[exit 1]
```

### tunn status --json

```console
$ /home/runner/.cache/tunn.sh/tunn status --json
{"running":false,"pid":0,"mode":"none","state_dir":"/home/runner/.local/state/tunn.sh","log_path":"/home/runner/.local/state/tunn.sh/daemon.log","binary":"/home/runner/.cache/tunn.sh/tunn","web":{"installed":false,"running":false,"mode":"none","listen":"127.0.0.1:22879","pac_state":"not-installed"}}
[exit 1]
```

### tunn netcheck from inside the runner (NAT class, mapped endpoint, relay RTT/region)

```console
$ /home/runner/.cache/tunn.sh/tunn netcheck
nat          cone
stun         tunn.sh:3478 · rtt 103ms (2nd stun.chat.bilibili.com:3478,stun.cloudflare.com:3478)
external     172.134.210.180:49176
hairpin      yes
local        10.1.0.117:58504
             172.17.0.1:58504
relay        tunn.sh · rtt 41ms · region sjc
portal       captive portal detected — sign in at https://tunn.sh/generate_204
note         stun leg tunn.sh:3478 → mapped 172.134.210.180:49176
note         stun leg stun.chat.bilibili.com:3478 → mapped 172.134.210.180:49176
note         stun leg stun.cloudflare.com:3478 → mapped 172.134.210.180:49176
[exit 0]
```

### the user service that keeps the node alive

```console
$ sh -c systemctl --user status --no-pager 2>&1 | head -12; launchctl list 2>/dev/null | grep -i tunn || true
● runnervm5g69j
    State: running
    Units: 150 loaded (incl. loaded aliases)
     Jobs: 0 queued
   Failed: 0 units
    Since: Sat 2026-12-12 18:17:31 UTC; 11s ago
  systemd: 259.9-0ubuntu0.1
  Tainted: unmerged-bin
   CGroup: /user.slice/user-1001.slice/user@1001.service
           └─init.scope
             ├─1150 /usr/lib/systemd/systemd --user
             └─1183 "(sd-pam)"
[exit 0]
```

### ssh config written by connect

```console
$ sh -c sed -n "1,60p" "$HOME/.ssh/config" 2>&1; true
# >>> tunn.sh connect (managed) >>>
Host tunn.sh
  ProxyCommand ~/.local/bin/tunn dial -- %h %p
Host *.tunn
  ProxyCommand ~/.local/bin/tunn dial -- %h %p
  ServerAliveInterval 0
# <<< tunn.sh connect (managed) <<<
[exit 0]
```

### NODE READY

node name: <could not parse from tunn status>
the outside controller dials it as `ssh -J tunn.sh <name> 'hostname; whoami; uname -srm'`
##[notice]<unknown>

### hold skipped

sleep_seconds=0: the runner exits immediately after the probe.

===== evidence (/tmp/tunn-probe-evidence.md) =====

### run context

Linux 7.0.0-1020-azure x86_64 · runner Linux/X64 · image ubuntu26 20261129.15.1 · phase C · sleep 0s · client advertised by the relay will be linux/amd64

### id

```console
$ id
uid=1001(runner) gid=1001(runner) groups=1001(runner),4(adm),100(users),112(docker),999(systemd-journal)
[exit 0]
```

### /dev/net/tun and /dev/tun* (Linux TUN; macOS has no /dev/tun*)

```console
$ sh -c ls -l /dev/net/tun 2>&1; ls -l /dev/tun* 2>&1; true
crw-rw-rw- 1 root root 10, 200 Dec 12 18:17 /dev/net/tun
ls: cannot access '/dev/tun*': No such file or directory
[exit 0]
```

### sudo -n true (passwordless sudo available?)

```console
$ sudo -n true

[exit 0]
```

### systemd --user (Linux user service)

```console
$ sh -c command -v systemctl >/dev/null 2>&1 && { systemctl --user is-system-running 2>&1 || true; } || echo "no systemctl on PATH"
running
[exit 0]
```

### launchd (macOS user service domain)

```console
$ sh -c command -v launchctl >/dev/null 2>&1 && { launchctl print "gui/$(id -u)" 2>&1 | head -3; } || echo "no launchctl on PATH"
no launchctl on PATH
[exit 0]
```

### user linger / XDG_RUNTIME_DIR

```console
$ sh -c echo "XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-<unset>}"; ls -ld "${XDG_RUNTIME_DIR:-/run/user/$(id -u)}" 2>&1; true
XDG_RUNTIME_DIR=/run/user/1001
drwx------ 4 runner runner 160 Dec 12 18:17 /run/user/1001
[exit 0]
```

### no node state secret

TUNN_CI_NODE_STATE_B64 is unset: only the key identity is being restored.

### fingerprint of the injected room key

```console
$ ssh-keygen -lf /home/runner/work/_temp/tunn-ci-id_ed25519
256 SHA256:90loyMQhtIhQJZWqOjN6Wx39kR7H77CNqihrPzHaoRI ci-runner (ED25519)
[exit 0]
```

### restored identity fingerprint

```console
$ ssh-keygen -lf /home/runner/.ssh/id_ed25519
256 SHA256:90loyMQhtIhQJZWqOjN6Wx39kR7H77CNqihrPzHaoRI ci-runner (ED25519)
[exit 0]
```

### install the dialer

```console
$ sh -c curl -fsSL --max-time 25 https://tunn.sh/install.sh | sh
tunn.sh: fetching tunn client (linux/amd64)
tunn.sh: warning: could not fetch agent skill: exit status 255: Host key verification failed.
✔ installed tunn
  binary       /home/runner/.cache/tunn.sh/tunn (linked ~/.local/bin/tunn)
  ssh config   ~/.ssh/config (Host *.tunn)
  agent skill  skipped (unavailable)
  auto update  enabled
[exit 0]
```

### rejoin WITHOUT a code (`ssh tunn.sh connect | sh`: a machine the room already authorized)

```console
$ sh -c ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 tunn.sh connect | sh
Warning: Permanently added 'tunn.sh' (ED25519) to the list of known hosts.
tunn.sh: this machine's SSH key is not authorized as a node.
Authorize it from the room's TUI (a device key, ssh tunn.sh, [1] nodes → a):

  ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIN4XwghqNFE5Pwq6cbXrPIwgjobKViqzMr2zehzF3kQW

Or join with an invite code minted there ([1] nodes → i):

  ssh tunn.sh connect --code <code> | sh
[exit 1]
```

### tunn status on the runner

```console
$ /home/runner/.cache/tunn.sh/tunn status
tunn node: stopped
  mode:    none
  log:     /home/runner/.local/state/tunn.sh/daemon.log
  binary:  /home/runner/.cache/tunn.sh/tunn
web:     not installed
[exit 1]
```

### tunn status --json

```console
$ /home/runner/.cache/tunn.sh/tunn status --json
{"running":false,"pid":0,"mode":"none","state_dir":"/home/runner/.local/state/tunn.sh","log_path":"/home/runner/.local/state/tunn.sh/daemon.log","binary":"/home/runner/.cache/tunn.sh/tunn","web":{"installed":false,"running":false,"mode":"none","listen":"127.0.0.1:22879","pac_state":"not-installed"}}
[exit 1]
```

### tunn netcheck from inside the runner (NAT class, mapped endpoint, relay RTT/region)

```console
$ /home/runner/.cache/tunn.sh/tunn netcheck
nat          cone
stun         tunn.sh:3478 · rtt 103ms (2nd stun.chat.bilibili.com:3478,stun.cloudflare.com:3478)
external     172.134.210.180:49176
hairpin      yes
local        10.1.0.117:58504
             172.17.0.1:58504
relay        tunn.sh · rtt 41ms · region sjc
portal       captive portal detected — sign in at https://tunn.sh/generate_204
note         stun leg tunn.sh:3478 → mapped 172.134.210.180:49176
note         stun leg stun.chat.bilibili.com:3478 → mapped 172.134.210.180:49176
note         stun leg stun.cloudflare.com:3478 → mapped 172.134.210.180:49176
[exit 0]
```

### the user service that keeps the node alive

```console
$ sh -c systemctl --user status --no-pager 2>&1 | head -12; launchctl list 2>/dev/null | grep -i tunn || true
● runnervm5g69j
    State: running
    Units: 150 loaded (incl. loaded aliases)
     Jobs: 0 queued
   Failed: 0 units
    Since: Sat 2026-12-12 18:17:31 UTC; 11s ago
  systemd: 259.9-0ubuntu0.1
  Tainted: unmerged-bin
   CGroup: /user.slice/user-1001.slice/user@1001.service
           └─init.scope
             ├─1150 /usr/lib/systemd/systemd --user
             └─1183 "(sd-pam)"
[exit 0]
```

### ssh config written by connect

```console
$ sh -c sed -n "1,60p" "$HOME/.ssh/config" 2>&1; true
# >>> tunn.sh connect (managed) >>>
Host tunn.sh
  ProxyCommand ~/.local/bin/tunn dial -- %h %p
Host *.tunn
  ProxyCommand ~/.local/bin/tunn dial -- %h %p
  ServerAliveInterval 0
# <<< tunn.sh connect (managed) <<<
[exit 0]
```

### NODE READY

node name: <could not parse from tunn status>
the outside controller dials it as `ssh -J tunn.sh <name> 'hostname; whoami; uname -srm'`

### hold skipped

sleep_seconds=0: the runner exits immediately after the probe.
```

### macos-latest

The same path on macOS. This also exercises the harness portability of
identity restore — BSD `base64 -D` rather than GNU `--decode` — and the
decoded key reports the same fingerprint.

```text
### run context

Darwin 25.6.0 arm64 · runner macOS/ARM64 · image macos26 20261130.0538.1 · phase C · sleep 0s · client advertised by the relay will be darwin/arm64

### id

```console
$ id
uid=501(runner) gid=20(staff) groups=20(staff),12(everyone),61(localaccounts),79(_appserverusr),80(admin),81(_appserveradm),264(_webdeveloper),33(_appstore),98(_lpadmin),100(_lpoperator),204(_developer),250(_analyticsusers),395(com.apple.access_ftp),398(com.apple.access_screensharing),399(com.apple.access_ssh),400(com.apple.access_remote_ae),701(com.apple.sharepoint.group.1)
[exit 0]
```

### /dev/net/tun and /dev/tun* (Linux TUN; macOS has no /dev/tun*)

```console
$ sh -c ls -l /dev/net/tun 2>&1; ls -l /dev/tun* 2>&1; true
ls: /dev/net/tun: No such file or directory
ls: /dev/tun*: No such file or directory
[exit 0]
```

### sudo -n true (passwordless sudo available?)

```console
$ sudo -n true

[exit 0]
```

### systemd --user (Linux user service)

```console
$ sh -c command -v systemctl >/dev/null 2>&1 && { systemctl --user is-system-running 2>&1 || true; } || echo "no systemctl on PATH"
no systemctl on PATH
[exit 0]
```

### launchd (macOS user service domain)

```console
$ sh -c command -v launchctl >/dev/null 2>&1 && { launchctl print "gui/$(id -u)" 2>&1 | head -3; } || echo "no launchctl on PATH"
gui/501 = {
	type = login
	handle = 100002
[exit 0]
```

### user linger / XDG_RUNTIME_DIR

```console
$ sh -c echo "XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-<unset>}"; ls -ld "${XDG_RUNTIME_DIR:-/run/user/$(id -u)}" 2>&1; true
XDG_RUNTIME_DIR=<unset>
ls: /run/user/501: No such file or directory
[exit 0]
```

### no node state secret

TUNN_CI_NODE_STATE_B64 is unset: only the key identity is being restored.

### fingerprint of the injected room key

```console
$ ssh-keygen -lf /Users/runner/work/_temp/tunn-ci-id_ed25519
256 SHA256:90loyMQhtIhQJZWqOjN6Wx39kR7H77CNqihrPzHaoRI ci-runner (ED25519)
[exit 0]
```

### restored identity fingerprint

```console
$ ssh-keygen -lf /Users/runner/.ssh/id_ed25519
256 SHA256:90loyMQhtIhQJZWqOjN6Wx39kR7H77CNqihrPzHaoRI ci-runner (ED25519)
[exit 0]
```

### install the dialer

```console
$ sh -c curl -fsSL --max-time 25 https://tunn.sh/install.sh | sh
tunn.sh: fetching tunn client (darwin/arm64)
tunn.sh: warning: could not fetch agent skill: exit status 255: Host key verification failed.
✔ installed tunn
  binary       /Users/runner/.cache/tunn.sh/tunn (linked ~/.local/bin/tunn)
  ssh config   ~/.ssh/config (Host *.tunn)
  agent skill  skipped (unavailable)
  auto update  enabled
[exit 0]
```

### rejoin WITHOUT a code (`ssh tunn.sh connect | sh`: a machine the room already authorized)

```console
$ sh -c ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 tunn.sh connect | sh
Warning: Permanently added 'tunn.sh' (ED25519) to the list of known hosts.
tunn.sh: this machine's SSH key is not authorized as a node.
Authorize it from the room's TUI (a device key, ssh tunn.sh, [1] nodes → a):

  ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIN4XwghqNFE5Pwq6cbXrPIwgjobKViqzMr2zehzF3kQW

Or join with an invite code minted there ([1] nodes → i):

  ssh tunn.sh connect --code <code> | sh
[exit 1]
```

### tunn status on the runner

```console
$ /Users/runner/.cache/tunn.sh/tunn status
tunn node: stopped
  mode:    none
  log:     /Users/runner/.local/state/tunn.sh/daemon.log
  binary:  /Users/runner/.cache/tunn.sh/tunn
web:     not installed
[exit 1]
```

### tunn status --json

```console
$ /Users/runner/.cache/tunn.sh/tunn status --json
{"running":false,"pid":0,"mode":"none","state_dir":"/Users/runner/.local/state/tunn.sh","log_path":"/Users/runner/.local/state/tunn.sh/daemon.log","binary":"/Users/runner/.cache/tunn.sh/tunn","web":{"installed":false,"running":false,"mode":"none","listen":"127.0.0.1:22879","pac_state":"not-installed"}}
[exit 1]
```

### tunn netcheck from inside the runner (NAT class, mapped endpoint, relay RTT/region)

```console
$ /Users/runner/.cache/tunn.sh/tunn netcheck
nat          cone
stun         tunn.sh:3478 · rtt 98ms (2nd stun.chat.bilibili.com:3478,stun.cloudflare.com:3478)
external     13.105.117.248:37201
hairpin      no
local        192.168.64.11:53540
relay        tunn.sh · rtt 5ms · region sjc
portal       captive portal detected — sign in at https://tunn.sh/generate_204
note         stun leg tunn.sh:3478 → mapped 13.105.117.248:37201
note         stun leg stun.chat.bilibili.com:3478 → mapped 13.105.117.248:37201
note         stun leg stun.cloudflare.com:3478 → mapped 13.105.117.248:37201
[exit 0]
```

### the user service that keeps the node alive

```console
$ sh -c systemctl --user status --no-pager 2>&1 | head -12; launchctl list 2>/dev/null | grep -i tunn || true
sh: systemctl: command not found
[exit 0]
```

### ssh config written by connect

```console
$ sh -c sed -n "1,60p" "$HOME/.ssh/config" 2>&1; true
# >>> tunn.sh connect (managed) >>>
Host tunn.sh
  ProxyCommand ~/.local/bin/tunn dial -- %h %p
Host *.tunn
  ProxyCommand ~/.local/bin/tunn dial -- %h %p
  ServerAliveInterval 0
# <<< tunn.sh connect (managed) <<<
[exit 0]
```

### NODE READY

node name: <could not parse from tunn status>
the outside controller dials it as `ssh -J tunn.sh <name> 'hostname; whoami; uname -srm'`
##[notice]<unknown>

### hold skipped

sleep_seconds=0: the runner exits immediately after the probe.

===== evidence (/tmp/tunn-probe-evidence.md) =====

### run context

Darwin 25.6.0 arm64 · runner macOS/ARM64 · image macos26 20261130.0538.1 · phase C · sleep 0s · client advertised by the relay will be darwin/arm64

### id

```console
$ id
uid=501(runner) gid=20(staff) groups=20(staff),12(everyone),61(localaccounts),79(_appserverusr),80(admin),81(_appserveradm),264(_webdeveloper),33(_appstore),98(_lpadmin),100(_lpoperator),204(_developer),250(_analyticsusers),395(com.apple.access_ftp),398(com.apple.access_screensharing),399(com.apple.access_ssh),400(com.apple.access_remote_ae),701(com.apple.sharepoint.group.1)
[exit 0]
```

### /dev/net/tun and /dev/tun* (Linux TUN; macOS has no /dev/tun*)

```console
$ sh -c ls -l /dev/net/tun 2>&1; ls -l /dev/tun* 2>&1; true
ls: /dev/net/tun: No such file or directory
ls: /dev/tun*: No such file or directory
[exit 0]
```

### sudo -n true (passwordless sudo available?)

```console
$ sudo -n true

[exit 0]
```

### systemd --user (Linux user service)

```console
$ sh -c command -v systemctl >/dev/null 2>&1 && { systemctl --user is-system-running 2>&1 || true; } || echo "no systemctl on PATH"
no systemctl on PATH
[exit 0]
```

### launchd (macOS user service domain)

```console
$ sh -c command -v launchctl >/dev/null 2>&1 && { launchctl print "gui/$(id -u)" 2>&1 | head -3; } || echo "no launchctl on PATH"
gui/501 = {
	type = login
	handle = 100002
[exit 0]
```

### user linger / XDG_RUNTIME_DIR

```console
$ sh -c echo "XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-<unset>}"; ls -ld "${XDG_RUNTIME_DIR:-/run/user/$(id -u)}" 2>&1; true
XDG_RUNTIME_DIR=<unset>
ls: /run/user/501: No such file or directory
[exit 0]
```

### no node state secret

TUNN_CI_NODE_STATE_B64 is unset: only the key identity is being restored.

### fingerprint of the injected room key

```console
$ ssh-keygen -lf /Users/runner/work/_temp/tunn-ci-id_ed25519
256 SHA256:90loyMQhtIhQJZWqOjN6Wx39kR7H77CNqihrPzHaoRI ci-runner (ED25519)
[exit 0]
```

### restored identity fingerprint

```console
$ ssh-keygen -lf /Users/runner/.ssh/id_ed25519
256 SHA256:90loyMQhtIhQJZWqOjN6Wx39kR7H77CNqihrPzHaoRI ci-runner (ED25519)
[exit 0]
```

### install the dialer

```console
$ sh -c curl -fsSL --max-time 25 https://tunn.sh/install.sh | sh
tunn.sh: fetching tunn client (darwin/arm64)
tunn.sh: warning: could not fetch agent skill: exit status 255: Host key verification failed.
✔ installed tunn
  binary       /Users/runner/.cache/tunn.sh/tunn (linked ~/.local/bin/tunn)
  ssh config   ~/.ssh/config (Host *.tunn)
  agent skill  skipped (unavailable)
  auto update  enabled
[exit 0]
```

### rejoin WITHOUT a code (`ssh tunn.sh connect | sh`: a machine the room already authorized)

```console
$ sh -c ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 tunn.sh connect | sh
Warning: Permanently added 'tunn.sh' (ED25519) to the list of known hosts.
tunn.sh: this machine's SSH key is not authorized as a node.
Authorize it from the room's TUI (a device key, ssh tunn.sh, [1] nodes → a):

  ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIN4XwghqNFE5Pwq6cbXrPIwgjobKViqzMr2zehzF3kQW

Or join with an invite code minted there ([1] nodes → i):

  ssh tunn.sh connect --code <code> | sh
[exit 1]
```

### tunn status on the runner

```console
$ /Users/runner/.cache/tunn.sh/tunn status
tunn node: stopped
  mode:    none
  log:     /Users/runner/.local/state/tunn.sh/daemon.log
  binary:  /Users/runner/.cache/tunn.sh/tunn
web:     not installed
[exit 1]
```

### tunn status --json

```console
$ /Users/runner/.cache/tunn.sh/tunn status --json
{"running":false,"pid":0,"mode":"none","state_dir":"/Users/runner/.local/state/tunn.sh","log_path":"/Users/runner/.local/state/tunn.sh/daemon.log","binary":"/Users/runner/.cache/tunn.sh/tunn","web":{"installed":false,"running":false,"mode":"none","listen":"127.0.0.1:22879","pac_state":"not-installed"}}
[exit 1]
```

### tunn netcheck from inside the runner (NAT class, mapped endpoint, relay RTT/region)

```console
$ /Users/runner/.cache/tunn.sh/tunn netcheck
nat          cone
stun         tunn.sh:3478 · rtt 98ms (2nd stun.chat.bilibili.com:3478,stun.cloudflare.com:3478)
external     13.105.117.248:37201
hairpin      no
local        192.168.64.11:53540
relay        tunn.sh · rtt 5ms · region sjc
portal       captive portal detected — sign in at https://tunn.sh/generate_204
note         stun leg tunn.sh:3478 → mapped 13.105.117.248:37201
note         stun leg stun.chat.bilibili.com:3478 → mapped 13.105.117.248:37201
note         stun leg stun.cloudflare.com:3478 → mapped 13.105.117.248:37201
[exit 0]
```

### the user service that keeps the node alive

```console
$ sh -c systemctl --user status --no-pager 2>&1 | head -12; launchctl list 2>/dev/null | grep -i tunn || true
sh: systemctl: command not found
[exit 0]
```

### ssh config written by connect

```console
$ sh -c sed -n "1,60p" "$HOME/.ssh/config" 2>&1; true
# >>> tunn.sh connect (managed) >>>
Host tunn.sh
  ProxyCommand ~/.local/bin/tunn dial -- %h %p
Host *.tunn
  ProxyCommand ~/.local/bin/tunn dial -- %h %p
  ServerAliveInterval 0
# <<< tunn.sh connect (managed) <<<
[exit 0]
```

### NODE READY

node name: <could not parse from tunn status>
the outside controller dials it as `ssh -J tunn.sh <name> 'hostname; whoami; uname -srm'`

### hold skipped

sleep_seconds=0: the runner exits immediately after the probe.
```

---

## controller side — captured on the room node `engineer-tunn-sh` (this host)

# Controller-side capture (host engineer-tunn-sh)

Captured 2026-12-12T18:19:06Z on the room node that filed the card.

## the room as the controller sees it, before the probe

```console
$ ~/.local/bin/tunn status
tunn node: connected (pid 3700 · up 1h 21m)
  node:    engineer-tunn-sh · room hazy-gecko-59
  relay:   tunn.sh (:22)
  direct:  symmetric · udp :48508 (1 candidates)
  shell:   hc attach
  mode:    detached
  log:     /opt/data/.local/state/tunn.sh/daemon.log
  binary:  /opt/data/.cache/tunn.sh/tunn
web:     not installed
[exit 0]
```

```console
$ ssh -o BatchMode=yes tunn.sh info
room hazy-gecko-59 · you are engineer-tunn-sh · nodes you can reach (1/2 online)

laptop    darwin/arm64   nrt · cone · up 1h   7717df5b4413 (current)   ssh laptop.tunn
  this is my laptop computer, it's usually in a vpn env to get around
  network limitation.

tinybox   offline
  this is a remote computer running in california, mostly used as a remote
  box
[exit 0]
```

## the controller mechanism: dial an in-room node over the central relay only

No dialer is used on this side beyond the managed ProxyCommand; the same
relay-only shape a CI controller would use is `ssh -J tunn.sh <node> ...`.

```console
$ ssh -F /dev/null -o BatchMode=yes -o IdentitiesOnly=yes -i ~/.ssh/id_ed25519 -J tunn.sh laptop 'hostname; whoami; uname -srm'
Mengs-MBP.local
meng
Darwin 27.0.0 arm64
[exit 0]
```
