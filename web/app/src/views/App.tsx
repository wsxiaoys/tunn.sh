import { useEffect, useRef, useState } from "preact/hooks";
import { relayURL, rememberRelay } from "../config";
import {
  type Device,
  deviceLabel,
  forgetDevice,
  getSetting,
  loadDevice,
  loadOrCreateDevice,
  setSetting,
} from "../crypto/device";
import { openControl, type RelayError } from "../net/relay";
import type { Msg } from "../proto/webproto";
import { isIOS, standalone } from "../platform";
import { nodeFromPath, usePath } from "../router";
import { errorAction } from "./errors";
import { Home } from "./Home";
import { Icon } from "./icons";
import { Terminal } from "./Terminal";

type Phase =
  | { k: "loading" }
  | { k: "unpaired" }
  | { k: "install" } // iOS browser tab with a pairing link: install first, pair in the app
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

// iOS keeps a Home Screen web app's storage apart from the browser's: a key
// paired in a tab doesn't reach the app (and Safari deletes it after 7 days).
// So an iOS tab with a pairing link asks to be added to the Home Screen
// instead, and the app pairs on its first launch.
const IN_BROWSER = "tunn.pair-in-browser"; // the user chose to stay in the tab

/**
 * Makes "Add to Home Screen" keep this exact URL, pairing link included:
 * iOS opens a manifest's start_url ("/") instead of the page that was added.
 */
function keepURLOnInstall() {
  document.querySelector('link[rel="manifest"]')?.remove();
}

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
  const [phase, setPhase] = useState<Phase>({ k: "loading" });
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
              setPhase({ k: "revoked", msg: "This browser was removed from the room." });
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
            setPhase({ k: "failed", msg: "The connection closed before the admin approved this browser." });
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
    let pairing = readPairing();
    if (pairing && standalone && (await getSetting("paired")) === "1" && (await loadDevice())) {
      // Launched from a Home Screen icon that still carries the (used) link.
      pairing = null;
      wipePairing("/");
    }
    if (pairing && isIOS && !standalone && !sessionStorage.getItem(IN_BROWSER)) {
      keepURLOnInstall();
      setPhase({ k: "install" });
      return;
    }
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

  function pairInBrowser() {
    sessionStorage.setItem(IN_BROWSER, "1");
    setPhase({ k: "loading" });
    boot().catch((e) => setPhase({ k: "failed", msg: String(e) }));
  }

  useEffect(() => {
    boot().catch((e) => setPhase({ k: "failed", msg: String(e) }));

    // iOS drops sockets in the background: reconnect at once when visible.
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
  return <Gate phase={phase} device={device} relay={relay} onPairInBrowser={pairInBrowser} />;
}

function Gate({
  phase,
  device,
  relay,
  onPairInBrowser,
}: {
  phase: Phase;
  device: Device | null;
  relay: string;
  onPairInBrowser: () => void;
}) {
  const relayHost = relay ? new URL(relay).host : "";
  switch (phase.k) {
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
        <Card title="Pair this browser">
          <p>This browser isn't part of a room yet.</p>
          <ol>
            <li>
              Open the admin TUI: <code>ssh tunn.sh</code>
            </li>
            <li>
              Press <kbd>2</kbd> (devices), then <kbd>a</kbd> and pick <em>browser</em>.
            </li>
            <li>Open the link it shows in this browser, or scan the QR code with a phone.</li>
          </ol>
          <PasteLink />
        </Card>
      );
    case "install":
      return <Install onPairInBrowser={onPairInBrowser} />;
    case "pairing":
      return (
        <Card title="Pair this browser">
          <p>
            Relay <code>{relayHost}</code>
          </p>
          {phase.fingerprint ? (
            <>
              <p>Waiting for the admin to approve this browser in the TUI.</p>
              <p>
                Check the TUI shows the same key:
                <br />
                <code class="fp">{phase.fingerprint}</code>
              </p>
            </>
          ) : (
            <p>
              Sending this browser's key <code class="fp">{device?.fingerprint}</code>…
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
            Forget this browser's key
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

/** iOS tab with a pairing link: add to the Home Screen, pair in the app. */
function Install({ onPairInBrowser }: { onPairInBrowser: () => void }) {
  return (
    <main class="gate">
      <div class="card install">
        <img class="appicon" src="/apple-touch-icon.png" alt="" width="64" height="64" />
        <h1>Add tunn.sh to your Home Screen</h1>
        <p class="muted">
          It opens full screen like an app, and pairs there. A key paired in this tab stays in the browser and Safari
          deletes it after 7 days without a visit.
        </p>
        <ol class="steps">
          <li>
            <span class="num">1</span>
            <span>
              Tap <b>Share</b> <span class="glyph"><Icon name="share" /></span> in the toolbar (on newer iOS: <b>⋯</b>{" "}
              first)
            </span>
          </li>
          <li>
            <span class="num">2</span>
            <span>
              Choose <b>Add to Home Screen</b> <span class="glyph"><Icon name="add-square" /></span>
              {" "}and keep <b>Open as Web App</b> on
            </span>
          </li>
          <li>
            <span class="num">3</span>
            <span>
              Open <b>tunn.sh</b> from your Home Screen: it pairs on its first launch
            </span>
          </li>
        </ol>
        <p class="muted small">Do it within a few minutes: the pairing link expires.</p>
        <button type="button" class="link" onClick={onPairInBrowser}>
          Pair in this browser instead
        </button>
      </div>
    </main>
  );
}

/** A pairing link copied from elsewhere (e.g. a Home Screen app opened without it). */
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
