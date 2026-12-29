# App Review notes — tunn.sh for iOS

This document is the reviewer-facing text for the App Store / TestFlight
submission of the tunn.sh iOS client. The wording and the command names below
are checked against the app's own demo command table
(`flutter/lib/features/terminal/data/demo_terminal_session.dart`) and its
bundled demo tree (`flutter/lib/features/sftp/data/demo_sftp_session.dart`), so
the steps name only commands and files the demo implements.

## Optional System VPN (NEPacketTunnelProvider)

The app's primary function is an SSH client (terminal, SFTP file browser, and
in-app loopback web preview) for machines the user owns and runs the tunn.sh
agent on.

In addition, the app includes an **optional, user-initiated** System VPN (Exit
Node) mode implemented via an `NEPacketTunnelProvider` extension
(`PacketTunnel`). The VPN profile is **never** installed or activated
automatically on launch, during pairing, or on the demo path. It is only
installed and enabled if the user pairs a room and explicitly toggles **System
VPN** in the app's Network settings.

When enabled by the user:

- The tunnel routes device traffic (excluding local/private LAN ranges) through
  an in-process userspace network stack and forwards it end-to-end encrypted
  over QUIC directly to the user's own chosen room node, authenticated with the
  device's SSH key (a non-exportable NIST P-256 key in Apple Secure Enclave when
  supported, with a software Ed25519 fallback) and pinned to the node's Ed25519
  host key.
- There is no developer-operated VPN server or exit infrastructure: traffic
  exits only through the user's own machine.
- **Zero data collection or logging:** No VPN or session traffic is logged,
  inspected, collected, or shared with any third party. There are no
  third-party analytics or tracking SDKs. Session traffic is encrypted end to
  end between the device and the user's machines; the room relay only forwards
  opaque ciphertext it cannot read (and Exit Node traffic connects directly to
  the user's node without traversing the relay). No account is needed and no
  personal data is collected by the developer.

## About tunn.sh

tunn.sh is an SSH client for the machines the user owns. The user runs the
tunn.sh agent on their own servers; the agent joins a "room" reachable through a
relay. The app holds a device key, lists the machines in that room, and opens an
SSH terminal, an SFTP file browser, and an in-app browser to them. There is no
tunn.sh-hosted content, no feed, no ads, no tracking and no third-party
analytics.

## No accounts, no sign-in

The app has no account system and no sign-in. On first launch it generates a
non-exportable NIST P-256 key pair in Apple Secure Enclave when supported (or
falls back to a software Ed25519 key pair in the device Keychain when Secure
Enclave is unavailable) and lands on the **Get started** (**Connect your
machines**) screen, where the user can tap **Create a room** to start a new
room directly with this device's key, or tap **Join an existing room** to pair
from the devices tab of `ssh tunn.sh` by scanning its QR code or pasting its
pairing link. Nothing is registered anywhere; no email address or account is
collected.

## Demo path (please use this to review the app)

Because real use needs a room and a machine the user owns, the app ships an
in-app **demo** that makes its core screens reachable with no room, no key, no
network and no account. The submitted build includes the demo by default.

1. Open the app. First launch shows the **Get started** (**Connect your
   machines**) screen with **Create a room** and **Join an existing room**.
2. Tap **Try the demo** below those options.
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

Camera: only when the user taps **Scan QR code** (under **Join an existing
room**) to pair a room, or captures a file to upload over SFTP. Photo library:
only to choose files to upload over SFTP. Location
(`NSLocationWhenInUseUsageDescription`): tunn.sh does not use your location,
but file selection providers may require this permission. Local Network: only
after pairing a room, for direct LAN QUIC connections to the user's machines.
Notifications: only after a room is paired, for agent alerts. VPN configuration
(`NEPacketTunnelProvider`): only if the user explicitly toggles **System VPN**
in Network settings after pairing a room. None of these is needed for the demo.

## The real product, and why it cannot be exercised from review

The real client connects over SSH to machines the user owns, normally direct
peer-to-peer and through the room's relay when a direct path is unavailable. A
review device has no room and no node, so the terminal, the file browser and the
**Web** tab (the third tab alongside **Inbox** and **Room**) all depend on
external state that a reviewer does not have. The demo above is the substitute.

### The Web tab and the ATS exception

The app's **Web** tab browser (`WKWebView`) opens plain-HTTP developer services running on
the user's own machines (`http://<node>.tunn:<port>`, forwarded over SSH through
an in-app loopback SOCKS5 proxy or the optional System VPN) as well as
user-entered web URLs. Because `WKWebView` must load plain-HTTP developer
origins and arbitrary user-entered URLs, the app sets
`NSAllowsArbitraryLoadsInWebContent` in `flutter/ios/Runner/Info.plist`. That
exception is scoped strictly to `WKWebView` web content while standard ATS
remains enforced for all native app networking.

### Encryption

`flutter/ios/Runner/Info.plist` sets `ITSAppUsesNonExemptEncryption` to
`false`: the app uses standard, exempt protocols (SSH and TLS 1.3 over QUIC)
and the platform's own crypto, and it implements no proprietary or non-exempt
cryptography of its own.

## Build flag

The demo is compiled in by default, which is the build submitted for review. It
can be removed from a build with `--dart-define=TUNN_DEMO=false`; a build
produced that way shows no **Try the demo** entry anywhere.
