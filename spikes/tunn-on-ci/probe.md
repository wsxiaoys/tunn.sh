# probe.md — raw evidence, verbatim from the run logs

What this proves: a GitHub-**hosted** runner joins a tunn room as a **node** using a
pre-authorized fixed identity (no invite code, no per-run human action) and is then
**controlled from outside** with `ssh <node>.tunn`. Harness:
`.github/workflows/tunn-probe.yml` (dispatch-only) + `probe-lib.sh`.

Both jobs were dispatched on the branch `spike/tunn-on-ci` after the two identities
below were authorized as nodes in the room `quiet-panda-10`:

| node | key | authorized |
|---|---|---|
| `ci-ubuntu` | `SHA256:e8hDWy3hTbQ9RywcB0upJSJ0n13ytvAhE0OBaI1Szm0` | `[1] nodes -> a` in the room TUI |
| `ci-macos`  | `SHA256:dJquQaRxrQyxNbmZbUv63UEneGoZi0GIf6EWgTdFpwU` | same |

The controller is the room's own device key (the identity that created the room).


## ubuntu-latest — run [49011018244](https://github.com/wsxiaoys/tunn.sh/actions/runs/49011018244)

image `ubuntu26 20261129.15.1`, runner `Linux/X64`, job held 300 s.

```console

### run context

Linux 7.0.0-1020-azure x86_64 · runner Linux/X64 · image ubuntu26 20261129.15.1 · phase C · sleep 300s · client advertised by the relay will be linux/amd64

### id

```console
$ id
uid=1001(runner) gid=1001(runner) groups=1001(runner),4(adm),100(users),112(docker),999(systemd-journal)
[exit 0]
```

### /dev/net/tun and /dev/tun* (Linux TUN; macOS has no /dev/tun*)

```console
$ sh -c ls -l /dev/net/tun 2>&1; ls -l /dev/tun* 2>&1; true
crw-rw-rw- 1 root root 10, 200 Dec 12 18:36 /dev/net/tun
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
drwx------ 4 runner runner 160 Dec 12 18:36 /run/user/1001
[exit 0]
```

### no node data-dir secret

TUNN_CI_NODE_STATE_B64 is unset: only the key identity is being restored.

### fingerprint of the injected room key

```console
$ ssh-keygen -lf /home/runner/work/_temp/tunn-ci-id_ed25519
256 SHA256:e8hDWy3hTbQ9RywcB0upJSJ0n13ytvAhE0OBaI1Szm0 ci-ubuntu (ED25519)
[exit 0]
```

### restored identity fingerprint

```console
$ ssh-keygen -lf /home/runner/.ssh/id_ed25519
256 SHA256:e8hDWy3hTbQ9RywcB0upJSJ0n13ytvAhE0OBaI1Szm0 ci-ubuntu (ED25519)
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
tunn.sh: no terminal to ask which shell; using the login shell (bash).
tunn.sh: pass --shell '<cmd>' to choose, e.g. --shell herdr
✔ installed /home/runner/.config/systemd/user/tunn.service
  starts at login · reconnects automatically
  `ssh <node>.tunn` runs: the login shell (bash)
  ssh config   ~/.ssh/config (Host *.tunn)
  agent skill  ~/.agents/skills/tunn
  auto update  enabled
  re-install without prompts: ssh tunn.sh connect | sh
[exit 0]
```

### tunn status on the runner

```console
$ /home/runner/.cache/tunn.sh/tunn status
tunn node: stopped
  mode:    systemd (/home/runner/.config/systemd/user/tunn.service)
  log:     /home/runner/.local/state/tunn.sh/daemon.log
  binary:  /home/runner/.cache/tunn.sh/tunn
web:     not installed
[exit 1]
```

### tunn status --json

```console
$ /home/runner/.cache/tunn.sh/tunn status --json
{"running":false,"pid":0,"mode":"systemd","unit_path":"/home/runner/.config/systemd/user/tunn.service","state_dir":"/home/runner/.local/state/tunn.sh","log_path":"/home/runner/.local/state/tunn.sh/daemon.log","binary":"/home/runner/.cache/tunn.sh/tunn","web":{"installed":false,"running":false,"mode":"none","listen":"127.0.0.1:22879","pac_state":"not-installed"}}
[exit 1]
```

### tunn netcheck from inside the runner (NAT class, mapped endpoint, relay RTT/region)

```console
$ /home/runner/.cache/tunn.sh/tunn netcheck
nat          cone
stun         tunn.sh:3478 · rtt 79ms (2nd stun.chat.bilibili.com:3478,stun.cloudflare.com:3478)
external     172.214.46.178:1088
hairpin      yes
local        10.1.0.213:51681
             172.17.0.1:51681
relay        tunn.sh · rtt 4ms · region sjc
portal       captive portal detected — sign in at https://tunn.sh/generate_204
note         stun leg tunn.sh:3478 → mapped 172.214.46.178:1088
note         stun leg stun.chat.bilibili.com:3478 → mapped 172.214.46.178:1088
note         stun leg stun.cloudflare.com:3478 → mapped 172.214.46.178:1088
[exit 0]
```

### the user service that keeps the node alive

```console
$ sh -c systemctl --user status --no-pager 2>&1 | head -12; launchctl list 2>/dev/null | grep -i tunn || true
● runnervm5g69j
    State: running
    Units: 153 loaded (incl. loaded aliases)
     Jobs: 0 queued
   Failed: 0 units
    Since: Sat 2026-12-12 18:36:45 UTC; 12s ago
  systemd: 259.9-0ubuntu0.1
  Tainted: unmerged-bin
   CGroup: /user.slice/user-1001.slice/user@1001.service
           ├─app.slice
           │ └─tunn.service
           │   ├─2543 /home/runner/.cache/tunn.sh/tunn daemon --relay tunn.sh
[exit 0]
```

### ssh config written by connect

```console
$ sh -c sed -n "1,60p" "$HOME/.ssh/config" 2>&1; true
# >>> tunn.sh connect (managed) >>>
Host tunn.sh
  ProxyCommand ~/.local/bin/tunn dial -- %h %p
  IdentityFile ~/.ssh/id_ed25519
Host *.tunn
  ProxyCommand ~/.local/bin/tunn dial -- %h %p
  ServerAliveInterval 0
  IdentityFile ~/.ssh/id_ed25519
# <<< tunn.sh connect (managed) <<<
[exit 0]
```

### NODE READY

node name: <could not parse from tunn status>
the outside controller dials it as `ssh -J tunn.sh <name> 'hostname; whoami; uname -srm'`

### holding the runner for 300s

started 2026-12-12T18:36:58Z

### hold finished

held 300s, ended 2026-12-12T18:41:58Z

### tunn status at the end of the hold

```console
$ /home/runner/.cache/tunn.sh/tunn status
tunn node: connected (pid 2543 · up 4m 59s)
  node:    ci-ubuntu · room quiet-panda-10
  relay:   tunn.sh (:22)
  direct:  cone · udp :48701 (3 candidates)
  mode:    systemd (/home/runner/.config/systemd/user/tunn.service)
  log:     /home/runner/.local/state/tunn.sh/daemon.log
  binary:  /home/runner/.cache/tunn.sh/tunn
web:     not installed
[exit 0]
```
﻿2026-12-12T18:41:58.4975125Z ##[group]Run actions/upload-artifact@v4
with:
  name: tunn-probe-ubuntu-latest-C-49011018244
  path: /tmp/tunn-probe-evidence.md
  if-no-files-found: warn
  retention-days: 14
  compression-level: 6
  overwrite: false
  include-hidden-files: false
env:
  PHASE: C
  SLEEP_SECONDS: 300
  EVID: /tmp/tunn-probe-evidence.md
##[endgroup]
(node:3050) [DEP0040] DeprecationWarning: The `punycode` module is deprecated. Please use a userland alternative instead.
(Use `node --trace-deprecation ...` to show where the warning was created)
With the provided path, there will be 1 file uploaded
Artifact name is valid!
Root directory input is valid!
Beginning upload of artifact content to blob storage
(node:3050) [DEP0169] DeprecationWarning: `url.parse()` behavior is not standardized and prone to errors that have security implications. Use the WHATWG URL API instead. CVEs are not issued for `url.parse()` vulnerabilities.
Uploaded bytes 2639
Finished uploading artifact content to blob storage!
SHA256 digest of uploaded artifact zip is 68615753737d47324e098f9e7c2e31ca25d829d6c43892dbb8dd7acf04c61f70
Finalizing artifact upload
Artifact tunn-probe-ubuntu-latest-C-49011018244.zip successfully finalized. Artifact ID 16632349287
Artifact tunn-probe-ubuntu-latest-C-49011018244 has been successfully uploaded! Final size is 2639 bytes. Artifact ID is 16632349287
Artifact download URL: https://github.com/wsxiaoys/tunn.sh/actions/runs/49011018244/artifacts/16632349287
﻿2026-12-12T18:41:59.2857486Z 
```


## macos-latest — run [49011298218](https://github.com/wsxiaoys/tunn.sh/actions/runs/49011298218)

image `macos26 20261207.0551.1`, runner `macOS/ARM64`, job held 300 s.

```console

### run context

Darwin 25.6.0 arm64 · runner macOS/ARM64 · image macos26 20261207.0551.1 · phase C · sleep 300s · client advertised by the relay will be darwin/arm64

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

### no node data-dir secret

TUNN_CI_NODE_STATE_B64 is unset: only the key identity is being restored.

### fingerprint of the injected room key

```console
$ ssh-keygen -lf /Users/runner/work/_temp/tunn-ci-id_ed25519
256 SHA256:dJquQaRxrQyxNbmZbUv63UEneGoZi0GIf6EWgTdFpwU ci-macos (ED25519)
[exit 0]
```

### restored identity fingerprint

```console
$ ssh-keygen -lf /Users/runner/.ssh/id_ed25519
256 SHA256:dJquQaRxrQyxNbmZbUv63UEneGoZi0GIf6EWgTdFpwU ci-macos (ED25519)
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
tunn.sh: no terminal to ask which shell; using the login shell (bash).
tunn.sh: pass --shell '<cmd>' to choose, e.g. --shell herdr
✔ installed /Users/runner/Library/LaunchAgents/sh.tunn.client.plist
  starts at login · reconnects automatically
  `ssh <node>.tunn` runs: the login shell (bash)
  ssh config   ~/.ssh/config (Host *.tunn)
  agent skill  ~/.agents/skills/tunn
  auto update  enabled
  re-install without prompts: ssh tunn.sh connect | sh
[exit 0]
```

### tunn status on the runner

```console
$ /Users/runner/.cache/tunn.sh/tunn status
tunn node: stopped
  mode:    launchd (/Users/runner/Library/LaunchAgents/sh.tunn.client.plist)
  log:     /Users/runner/.local/state/tunn.sh/daemon.log
  binary:  /Users/runner/.cache/tunn.sh/tunn
web:     not installed
[exit 1]
```

### tunn status --json

```console
$ /Users/runner/.cache/tunn.sh/tunn status --json
{"running":false,"pid":0,"mode":"launchd","unit_path":"/Users/runner/Library/LaunchAgents/sh.tunn.client.plist","state_dir":"/Users/runner/.local/state/tunn.sh","log_path":"/Users/runner/.local/state/tunn.sh/daemon.log","binary":"/Users/runner/.cache/tunn.sh/tunn","web":{"installed":false,"running":false,"mode":"none","listen":"127.0.0.1:22879","pac_state":"not-installed"}}
[exit 1]
```

### tunn netcheck from inside the runner (NAT class, mapped endpoint, relay RTT/region)

```console
$ /Users/runner/.cache/tunn.sh/tunn netcheck
nat          cone
stun         tunn.sh:3478 · rtt 97ms (2nd stun.chat.bilibili.com:3478,stun.cloudflare.com:3478)
external     13.105.117.138:45338
hairpin      no
local        192.168.64.8:61171
relay        tunn.sh · rtt 48ms · region sjc
portal       captive portal detected — sign in at https://tunn.sh/generate_204
note         stun leg tunn.sh:3478 → mapped 13.105.117.138:45338
note         stun leg stun.chat.bilibili.com:3478 → mapped 13.105.117.138:45338
note         stun leg stun.cloudflare.com:3478 → mapped 13.105.117.138:45338
[exit 0]
```

### the user service that keeps the node alive

```console
$ sh -c systemctl --user status --no-pager 2>&1 | head -12; launchctl list 2>/dev/null | grep -i tunn || true
sh: systemctl: command not found
1336	0	sh.tunn.client
[exit 0]
```

### ssh config written by connect

```console
$ sh -c sed -n "1,60p" "$HOME/.ssh/config" 2>&1; true
# >>> tunn.sh connect (managed) >>>
Host tunn.sh
  ProxyCommand ~/.local/bin/tunn dial -- %h %p
  IdentityFile ~/.ssh/id_ed25519
Host *.tunn
  ProxyCommand ~/.local/bin/tunn dial -- %h %p
  ServerAliveInterval 0
  IdentityFile ~/.ssh/id_ed25519
# <<< tunn.sh connect (managed) <<<
[exit 0]
```

### NODE READY

node name: <could not parse from tunn status>
the outside controller dials it as `ssh -J tunn.sh <name> 'hostname; whoami; uname -srm'`

### holding the runner for 300s

started 2026-12-12T18:39:46Z

### hold finished

held 300s, ended 2026-12-12T18:44:47Z

### tunn status at the end of the hold

```console
$ /Users/runner/.cache/tunn.sh/tunn status
tunn node: connected (pid 1336 · up 5m 1s)
  node:    ci-macos · room quiet-panda-10
  relay:   tunn.sh (:22)
  direct:  cone · udp :60731 (2 candidates)
  mode:    launchd (/Users/runner/Library/LaunchAgents/sh.tunn.client.plist)
  log:     /Users/runner/.local/state/tunn.sh/daemon.log
  binary:  /Users/runner/.cache/tunn.sh/tunn
web:     not installed
[exit 0]
```
﻿2026-12-12T18:44:47.9322270Z ##[group]Run actions/upload-artifact@v4
with:
  name: tunn-probe-macos-latest-C-49011298218
  path: /tmp/tunn-probe-evidence.md
  if-no-files-found: warn
  retention-days: 14
  compression-level: 6
  overwrite: false
  include-hidden-files: false
env:
  PHASE: C
  SLEEP_SECONDS: 300
  EVID: /tmp/tunn-probe-evidence.md
##[endgroup]
(node:7360) [DEP0040] DeprecationWarning: The `punycode` module is deprecated. Please use a userland alternative instead.
(Use `node --trace-deprecation ...` to show where the warning was created)
With the provided path, there will be 1 file uploaded
Artifact name is valid!
Root directory input is valid!
Beginning upload of artifact content to blob storage
(node:7360) [DEP0169] DeprecationWarning: `url.parse()` behavior is not standardized and prone to errors that have security implications. Use the WHATWG URL API instead. CVEs are not issued for `url.parse()` vulnerabilities.
Uploaded bytes 2601
Finished uploading artifact content to blob storage!
SHA256 digest of uploaded artifact zip is b55476cdf30c9a3703310cf7e32d698e0f036c68726407b366b39abe77ab4385
Finalizing artifact upload
Artifact tunn-probe-macos-latest-C-49011298218.zip successfully finalized. Artifact ID 16633165560
Artifact tunn-probe-macos-latest-C-49011298218 has been successfully uploaded! Final size is 2601 bytes. Artifact ID is 16633165560
Artifact download URL: https://github.com/wsxiaoys/tunn.sh/actions/runs/49011298218/artifacts/16633165560
﻿2026-12-12T18:44:49.3059530Z 
```

## The controller side (run outside the runner, while the job held)

```
$ ssh -i ~/.ssh/tunn-ci-admin -o IdentitiesOnly=yes tunn.sh info
room quiet-panda-10 · you are device-0783 (1/3 online)

ci-macos      darwin/arm64   sjc · cone · up 2m   7717df5b4413 (current)      ssh ci-macos.tunn

ci-ubuntu     linux/amd64    sjc · cone · up 2m   7717df5b4413 (current)      ssh ci-ubuntu.tunn

device-0783   offline
```

```
# -J does NOT forward a non-default identity to the jump hop; hand it the key:
$ K=$HOME/.ssh/tunn-ci-admin
$ ssh -F /dev/null -o BatchMode=yes -i $K -o IdentitiesOnly=yes \
    -o "ProxyCommand=ssh -F /dev/null -o BatchMode=yes -i $K -o IdentitiesOnly=yes -W %h:%p tunn.sh" \
    ci-ubuntu 'hostname; whoami; uname -srm'
runnervm5g69j
runner
Linux 7.0.0-1020-azure x86_64

$ ssh -F /dev/null -o BatchMode=yes -i $K -o IdentitiesOnly=yes \
    -o "ProxyCommand=ssh -F /dev/null -o BatchMode=yes -i $K -o IdentitiesOnly=yes -W %h:%p tunn.sh" \
    ci-macos 'hostname; whoami; uname -srm; sw_vers -productVersion'
sat12-bq165-04e1941a-3af1-448b-9f2c-fe8c47def271-C6773D29DE30.local
runner
Darwin 25.6.0 arm64
26.7.3
```

The node goes `offline` the moment the job ends (its 300 s hold was the control
window); re-joining needs no new invite (that is exactly what the run above does —
`ssh tunn.sh connect | sh` with the restored identity, `--code` absent).
