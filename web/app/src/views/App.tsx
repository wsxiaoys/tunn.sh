import { useEffect, useRef, useState } from "preact/hooks";
import { relayURL, rememberRelay } from "../config";
import {
  type Device,
  deviceLabel,
  forgetDevice,
  loadDevice,
  loadOrCreateDevice,
  setSetting,
} from "../crypto/device";
import { openControl, type RelayError } from "../net/relay";
import type { Msg } from "../proto/webproto";
import { isPhone } from "../platform";
import { nodeFromPath, usePath } from "../router";
import { errorAction } from "./errors";
import { Home } from "./Home";
import { Terminal } from "./Terminal";

type Phase =
  | { k: "phone" }
  | { k: "loading" }
  | { k: "unpaired" }
  | { k: "pairing"; fingerprint?: string } // waiting for the admin (fingerprint once claimed)
  | { k: "connecting"; retry?: number }
  | { k: "ready" }
  | { k: "revoked"; msg: string }
  | { k: "failed"; msg: string };

/** The pairing secret in the #fragment (it never reaches a server). */
function readPairing(): { token: string; relay?: string } | null {
  if (location.pathname !== "/pair") return null;
  const p = new URLSearchParams(location.hash.slice(1));
  const token = p.get("t");
  return token ? { token, relay: p.get("relay") ?? undefined } : null;
}
const wipePairing = (to = "/pair") => history.replaceState(null, "", to);

/** Turns a pasted pairing link into this page's /pair#… and loads it. */
function openPairingLink(text: string): boolean {
  let hash = "";
  try {
    hash = new URL(text.trim()).hash;
  } catch {
    return false;
  }
  if (!new URLSearchParams(hash.slice(1)).get("t")) return false;
  history.replaceState(null, "", "/pair" + hash);
  location.reload();
  return true;
}

export function App() {
  const [phase, setPhase] = useState<Phase>(isPhone ? { k: "phone" } : { k: "loading" });
  const [device, setDevice] = useState<Device | null>(null);
  const [relay, setRelay] = useState("");
  const [room, setRoom] = useState<Msg | null>(null);
  const ctl = useRef<{ close: () => void } | null>(null);
  const live = useRef(false); // signed in at least once on this socket
  const retry = useRef(0);
  const timer = useRef<number | undefined>(undefined);

  /**
   * Reconnects after a dropped socket — or a transient relay outage — with
   * exponential backoff (1s, 2s, … capped at 30s), never resending anything.
   */
  function reconnect(d: Device, url: string) {
    const n = retry.current++;
    const wait = Math.min(1000 * 2 ** n, 30_000);
    setPhase({ k: "connecting", retry: n + 1 });
    window.clearTimeout(timer.current);
    timer.current = window.setTimeout(() => connect(d, url), wait);
  }

  function connect(d: Device, url: string, token?: string) {
    ctl.current?.close();
    live.current = false;
    const label = deviceLabel();
    ctl.current = openControl(
      url,
      d,
      {
        onPending: (fp) => setPhase({ k: "pairing", fingerprint: fp }),
        onWelcome: () => {
          live.current = true;
          void setSetting("paired", "1");
          retry.current = 0;
          if (location.pathname === "/pair") history.replaceState(null, "", "/");
          setPhase({ k: "ready" });
        },
        onRoom: (m) => setRoom(m),
        onError: (e: RelayError) => {
          switch (errorAction(e.code, !!token)) {
            case "revoked":
              setPhase({ k: "revoked", msg: "This app was removed from the room." });
              break;
            case "unpaired":
              setPhase({ k: "unpaired" });
              break;
            case "retry":
              // The relay couldn't read its store: it has no answer about this
              // key, so reconnect with backoff like a dropped socket.
              reconnect(d, url);
              break;
            default:
              setPhase({ k: "failed", msg: e.message });
          }
        },
        onClose: (failed) => {
          if (failed) return;
          if (token && !live.current) {
            setPhase({ k: "failed", msg: "The connection closed before the admin approved this app." });
            return;
          }
          // Dropped: reconnect with backoff (never resends anything).
          reconnect(d, url);
        },
      },
      token,
      label,
    );
  }

  async function boot() {
    if (isPhone) return;
    const pairing = readPairing();
    if (pairing) wipePairing();
    if (pairing?.relay) await rememberRelay(pairing.relay);
    const url = await relayURL();
    setRelay(url);
    if (pairing) {
      const d = await loadOrCreateDevice();
      setDevice(d);
      setPhase({ k: "pairing" });
      connect(d, url, pairing.token);
      return;
    }
    const d = await loadDevice();
    if (!d) {
      setPhase({ k: "unpaired" });
      return;
    }
    setDevice(d);
    setPhase({ k: "connecting" });
    connect(d, url);
  }

  useEffect(() => {
    if (isPhone) return;
    boot().catch((e) => setPhase({ k: "failed", msg: String(e) }));

    // Reconnect at once when returning to a backgrounded tab.
    const onVis = () => {
      if (document.visibilityState === "visible" && retry.current > 0) {
        window.clearTimeout(timer.current);
        retry.current = 0;
        void loadDevice().then(async (d) => d && connect(d, await relayURL()));
      }
    };
    document.addEventListener("visibilitychange", onVis);
    return () => {
      document.removeEventListener("visibilitychange", onVis);
      ctl.current?.close();
    };
  }, []);

  const path = usePath();
  // Once the room is known, keep the page (and an open terminal) mounted
  // while the control socket reconnects; only show a small indicator.
  if (device && room && (phase.k === "ready" || phase.k === "connecting")) {
    const live = phase.k === "ready";
    const node = nodeFromPath(path);
    return node !== null ? (
      <Terminal key={node} name={node} room={room} device={device} relay={relay} live={live} />
    ) : (
      <Home room={room} live={live} />
    );
  }
  return <Gate phase={phase} device={device} relay={relay} />;
}

function Gate({
  phase,
  device,
  relay,
}: {
  phase: Phase;
  device: Device | null;
  relay: string;
}) {
  const relayHost = relay ? new URL(relay).host : "";
  switch (phase.k) {
    case "phone":
      return (
        <Card title="Desktops only">
          <p>This browser client is for desktops; on a phone use the tunn.sh iOS app</p>
        </Card>
      );
    case "loading":
    case "ready":
      return <Card title="tunn.sh">Loading…</Card>;
    case "connecting":
      return (
        <Card title="tunn.sh">
          {phase.retry ? `Reconnecting to ${relayHost} (attempt ${phase.retry})…` : `Connecting to ${relayHost}…`}
        </Card>
      );
    case "unpaired":
      return (
        <Card title="Pair this app">
          <p>This app isn't part of a room yet.</p>
          <ol>
            <li>
              Open the admin TUI: <code>ssh tunn.sh</code>
            </li>
            <li>
              Press <kbd>2</kbd> (devices), then <kbd>a</kbd> and pick <em>app</em>.
            </li>
            <li>Open the link it shows in this browser, or scan the QR code with a phone.</li>
          </ol>
          <PasteLink />
        </Card>
      );
    case "pairing":
      return (
        <Card title="Pair this app">
          <p>
            Relay <code>{relayHost}</code>
          </p>
          {phase.fingerprint ? (
            <>
              <p>Waiting for the admin to approve this app in the TUI.</p>
              <p>
                Check the TUI shows the same key:
                <br />
                <code class="fp">{phase.fingerprint}</code>
              </p>
            </>
          ) : (
            <p>
              Sending this app's key <code class="fp">{device?.fingerprint}</code>…
            </p>
          )}
        </Card>
      );
    case "revoked":
      return (
        <Card title="Removed">
          <p>{phase.msg}</p>
          <button
            type="button"
            onClick={() => void forgetDevice().then(() => location.assign("/"))}
          >
            Forget this app's key
          </button>
        </Card>
      );
    case "failed":
      return (
        <Card title="Couldn't connect">
          <p>{phase.msg}</p>
          <button type="button" onClick={() => location.assign("/")}>
            Try again
          </button>
        </Card>
      );
  }
}

function Card({ title, children }: { title: string; children: preact.ComponentChildren }) {
  return (
    <main class="gate">
      <div class="card">
        <h1>
          <span class="brand">tunn.sh</span> {title !== "tunn.sh" && <span class="muted">· {title}</span>}
        </h1>
        {children}
      </div>
    </main>
  );
}

/** A pairing link copied from elsewhere. */
function PasteLink() {
  const [bad, setBad] = useState(false);
  return (
    <form
      class="pastelink"
      onSubmit={(e) => {
        e.preventDefault();
        const v = new FormData(e.currentTarget).get("link");
        setBad(!openPairingLink(String(v ?? "")));
      }}
    >
      <label for="link" class="muted small">
        Or paste a pairing link
      </label>
      <div class="row">
        <input
          id="link"
          name="link"
          type="url"
          placeholder="https://app.tunn.sh/pair#t=…"
          autocomplete="off"
          autocapitalize="off"
          spellcheck={false}
          onInput={() => setBad(false)}
        />
        <button type="submit">Pair</button>
      </div>
      {bad && <p class="bad small">That isn't a pairing link.</p>}
    </form>
  );
}
