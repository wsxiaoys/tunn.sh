# App Review notes — tunn.sh for iOS

This document is the reviewer-facing text for the App Store / TestFlight
submission of the tunn.sh iOS client. The wording and the command names below
are checked against the app's own demo command table
(`flutter/lib/features/terminal/data/demo_terminal_session.dart`) and its
bundled demo tree (`flutter/lib/features/sftp/data/demo_sftp_session.dart`), so
the steps name only commands and files the demo implements.

## Not a VPN

This app is not a VPN. It does not use NetworkExtension, has no Packet Tunnel
Provider, does not create or manage a VPN configuration or profile, and does not
route device traffic through a tunnel. It opens ordinary SSH connections (with
SFTP transfers and loopback HTTP forwards carried inside them) to servers the
user explicitly configures and runs the tunn.sh agent on.

No user information is collected via VPN functionality, because the app has no
VPN functionality: no VPN data is collected or used, and none is shared with any
third party. There are no third-party analytics or tracking SDKs. Session
traffic is SSH-encrypted end to end between the device and the user's machines;
the relay only forwards ciphertext it cannot read. No account is needed and no
personal data is collected by the developer.

## About tunn.sh

tunn.sh is an SSH client for the machines the user owns. The user runs the
tunn.sh agent on their own servers; the agent joins a "room" reachable through a
relay. The app holds a device key, lists the machines in that room, and opens an
SSH terminal, an SFTP file browser, and an in-app browser to them. There is no
tunn.sh-hosted content, no feed, no ads, no tracking and no third-party
analytics.

## No accounts, no sign-in

The app has no account system and no sign-in. On first launch it generates an
Ed25519 key pair on the device. Pairing happens from the devices tab by scanning
the QR code that `ssh tunn.sh` prints on a machine the user owns, or by pasting
its pairing link. Nothing is registered anywhere; no email address or account is
collected.

## Demo path (please use this to review the app)

Because real use needs a room and a machine the user owns, the app ships an
in-app **demo** that makes its core screens reachable with no room, no key, no
network and no account. The submitted build includes the demo by default.

1. Open the app. First launch shows the **Join your room** screen.
2. Tap **Try the demo** below the pairing buttons.
3. The terminal opens on a scripted local session. Type — or use the input line
   at the bottom — `help`, `ls`, `ssh tunn.sh info`. The banner states it is a
   local demo session with no network and no servers; it echoes input and
   answers those commands from a built-in table.
4. Open the files button in the terminal header to browse the demo's bundled
   tree. Open `notes`, then `notes/todo.md`.
5. `exit` ends the session through the client's ordinary close path.

The commands the demo answers are exactly: `help`, `ls`, `cat README`, `pwd`,
`whoami`, `hostname`, `uname -a`, `ssh tunn.sh info`, `clear`, `exit`. Any other
input prints one line saying the demo only supports those commands.

### The demo path is local — how to see it

Put the device in **airplane mode** (or turn off Wi-Fi and cellular) *before*
tapping **Try the demo**. The terminal and the file browser behave identically
with no network: the session is scripted in the app and the file tree is bundled
in the app, so no socket is opened and no server is contacted. Nothing in the
demo writes to the saved room or to the device key, and no permission prompt
appears on the demo path.

### Permissions and why they exist

Camera: only when the user taps **Scan QR** to pair a room. Photo library: only
to choose files to upload over SFTP. Notifications: only after a room is paired,
for agent alerts. None of these is needed for the demo.

## The real product, and why it cannot be exercised from review

The real client connects over SSH to machines the user owns, normally direct
peer-to-peer and through the room's relay when a direct path is unavailable. A
review device has no room and no node, so the terminal, the file browser and the
browser tab all depend on external state that a reviewer does not have. The demo
above is the substitute.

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
