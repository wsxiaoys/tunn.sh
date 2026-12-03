# App Review notes — tunn.sh for iOS

This document is the reviewer-facing text for the App Store / TestFlight
submission of the tunn.sh iOS client. It is frozen for review: the wording and
the command names below are checked against the app's own demo command table
(`flutter/lib/features/terminal/data/demo_terminal_session.dart`), so the steps
name only commands the demo implements.

## What the app is

tunn.sh is an SSH client for the machines *you* own. You run the tunn.sh agent
on your own servers; they join a "room" addressed by a relay; the app holds a
device key, lists the machines in your room, and opens an SSH terminal — and a
file browser — to any of them. It is a developer tool, not a service: there is
no tunn.sh-hosted content, no feed, and no data the app shows you that you did
not set up yourself.

## No accounts, no sign-in

The app has no account system and no sign-in. It generates an Ed25519 keypair on
the device on first launch and pairs with a room you host: run `ssh tunn.sh` on a
machine you own and pair the app from the devices tab, scanning the QR code it
shows or pasting its pairing link. Nothing is registered anywhere; there is no
server account and no email address is collected.

Because the real product requires a room and a machine you own, the client
cannot be exercised end-to-end from a review device. The app therefore ships an
in-app **demo** that makes its core screens reachable with no room, no key, no
network and no account, which is also the answer to App Store guideline 4.2.

## Try the demo (the review path)

1. Open the app. On the first launch it shows **Join your room**.
2. Tap **Try the demo**.
3. The terminal opens on a scripted session. Type — or use the input line at the
   bottom — and try `help`, `ls`, and `ssh tunn.sh info`. The demo banners that
   it is a local session with no network and no servers, echoes what you type,
   and answers those commands from a built-in table.
4. From the terminal header, open the files button. This is the file browser;
   it browses the demo's bundled tree. Open `notes`, then `notes/todo.md`.
5. `exit` ends the session (the client's ordinary close path then runs).

The commands the demo answers are exactly: `help`, `ls`, `cat README`, `pwd`,
`whoami`, `hostname`, `uname -a`, `ssh tunn.sh info`, `clear`, `exit`. Anything
else prints one line saying the demo only supports those.

### The demo path is local — how to see it

Put the device in **airplane mode** (or turn off Wi-Fi and cellular) *before*
tapping **Try the demo**. The terminal and the file browser behave identically
with no network: the session is scripted in the app and the file tree is bundled
in the app, so no socket is opened and no server is contacted. Nothing in the
demo writes to the saved room or to the device key.

## The real product, and why it cannot be exercised from review

The real client connects over SSH to machines the user owns, over the room's
relay. A review device has no key enrolled on any machine and no node to reach,
so the terminal, the file browser and the browser tab all depend on external
state that a reviewer does not have. The demo above is the substitute.

### The browser tab and the ATS exception

The app's Browser opens `http://127.0.0.1:<port>`: a loopback address served
*by the app itself*, forwarding through its own SSH connection to the user's
machine. Because a web view loads that plain-HTTP loopback origin, the app sets
`NSAllowsArbitraryLoadsInWebContent` in `flutter/ios/Runner/Info.plist`. The
exception is scoped to web content and is required for local-forward browsing;
no other cleartext traffic is allowed, and no remote HTTP origin is loaded.

### Encryption

`flutter/ios/Runner/Info.plist` sets `ITSAppUsesNonExemptEncryption` to
`false`: the app uses SSH (a standard, exempt protocol) and the platform's own
crypto, and it implements no proprietary or non-exempt cryptography of its own.

## Build flag

The demo is compiled in by default, which is the build submitted for review. It
can be removed from a build with `--dart-define=TUNN_DEMO=false`; a build
produced that way shows no **Try the demo** entry anywhere.
