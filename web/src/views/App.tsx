import { useEffect, useRef, useState } from "preact/hooks";
import { relayURL, rememberRelay } from "../config";
import {
  type Device,
  deviceLabel,
  forgetDevice,
  loadDevice,
  loadOrCreateDevice,
} from "../crypto/device";
import { openControl, type RelayError } from "../net/relay";
import type { Msg } from "../proto/webproto";
import { nodeFromPath, usePath } from "../router";
import { Home } from "./Home";
import { Terminal } from "./Terminal";

type Phase =
  | { k: "loading" }
  | { k: "unpaired" }
  | { k: "pairing"; fingerprint?: string } // waiting for the admin (fingerprint once claimed)
  | { k: "connecting"; retry?: number }
  | { k: "ready" }
  | { k: "revoked"; msg: string }
  | { k: "failed"; msg: string };

/** Reads and wipes the pairing secret from the #fragment (it never reaches a server). */
function takePairing(): { token: string; relay?: string } | null {
  if (location.pathname !== "/pair") return null;
  const p = new URLSearchParams(location.hash.slice(1));
  history.replaceState(null, "", "/pair");
  const token = p.get("t");
  return token ? { token, relay: p.get("relay") ?? undefined } : null;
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
          retry.current = 0;
          if (location.pathname === "/pair") history.replaceState(null, "", "/");
          setPhase({ k: "ready" });
        },
        onRoom: (m) => setRoom(m),
        onError: (e: RelayError) => {
          switch (e.code) {
            case "revoked":
              setPhase({ k: "revoked", msg: "This browser was removed from the room." });
              break;
            case "denied":
              setPhase(token ? { k: "failed", msg: e.message } : { k: "unpaired" });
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
          const n = retry.current++;
          const wait = Math.min(1000 * 2 ** n, 30_000);
          setPhase({ k: "connecting", retry: n + 1 });
          window.clearTimeout(timer.current);
          timer.current = window.setTimeout(() => connect(d, url), wait);
        },
      },
      token,
      label,
    );
  }

  useEffect(() => {
    (async () => {
      const pairing = takePairing();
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
    })().catch((e) => setPhase({ k: "failed", msg: String(e) }));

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
  return <Gate phase={phase} device={device} relay={relay} />;
}

function Gate({ phase, device, relay }: { phase: Phase; device: Device | null; relay: string }) {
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
              Press <kbd>2</kbd> (access), then <kbd>p</kbd> (pair a browser).
            </li>
            <li>Open the link it shows in this browser, or scan the QR code with a phone.</li>
          </ol>
        </Card>
      );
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
