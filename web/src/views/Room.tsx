import { useEffect, useState } from "preact/hooks";
import type { Device } from "../crypto/device";
import { checkPin, repin } from "../crypto/device";
import type { App as NodeApp, Msg, Node } from "../proto/webproto";
import { TerminalTab } from "./TerminalTab";

interface Tab {
  id: number;
  node: string;
  hostKey: string;
}

let nextTab = 1;

const isSafari = /Safari\//.test(navigator.userAgent) && !/Chrome\/|Chromium\/|Edg\//.test(navigator.userAgent);
const standalone =
  window.matchMedia?.("(display-mode: standalone)").matches || (navigator as { standalone?: boolean }).standalone;

export function Room({ device, relay, room }: { device: Device; relay: string; room: Msg }) {
  const nodes = room.nodes ?? [];
  const [sel, setSel] = useState(0);
  const [tabs, setTabs] = useState<Tab[]>([]);
  const [active, setActive] = useState(0); // 0 = overview, else tab id
  const [flash, setFlash] = useState("");
  const node = nodes[Math.min(sel, nodes.length - 1)];
  const jump = room.jump ?? "tunn.sh";

  useEffect(() => {
    document.title = `tunn.sh · ${room.room}`;
  }, [room.room]);

  async function openShell(n: Node) {
    if (!n.online || !n.host_key) return;
    if (!n.streams?.includes("web")) {
      setFlash(`${n.name} runs an older tunn client: reconnect it with \`ssh ${jump} connect | sh\``);
      return;
    }
    const pin = await checkPin(room.room ?? "", n.name, n.host_key);
    if (pin === "changed") {
      const ok = window.confirm(
        `WARNING: the host key of ${n.name} changed since this browser last connected.\n\n` +
          `This is expected only if tunn was reinstalled on ${n.name} (its cache was wiped). ` +
          `Otherwise someone may be impersonating it.\n\nTrust the new key?`,
      );
      if (!ok) return;
      await repin(room.room ?? "", n.name, n.host_key);
    }
    const t = { id: nextTab++, node: n.name, hostKey: n.host_key };
    setTabs((ts) => [...ts, t]);
    setActive(t.id);
  }

  function closeTab(id: number) {
    setTabs((ts) => ts.filter((t) => t.id !== id));
    setActive((a) => (a === id ? 0 : a));
  }

  async function copy(text: string) {
    try {
      await navigator.clipboard.writeText(text);
      setFlash("copied: " + text);
    } catch {
      setFlash("copy failed");
    }
  }

  useEffect(() => {
    if (!flash) return;
    const t = window.setTimeout(() => setFlash(""), 4000);
    return () => window.clearTimeout(t);
  }, [flash]);

  // Keyboard: ↑/↓ nodes and enter (overview only), alt+0..9 tabs.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.altKey && /^Digit[0-9]$/.test(e.code)) {
        const i = Number(e.code.slice(5));
        e.preventDefault();
        if (i === 0) setActive(0);
        else if (tabs[i - 1]) setActive(tabs[i - 1].id);
        return;
      }
      if (active !== 0 || e.metaKey || e.ctrlKey || e.altKey) return;
      if ((e.target as HTMLElement)?.closest?.("input,textarea,button")) return;
      if (e.key === "ArrowDown" || e.key === "j") setSel((s) => Math.min(s + 1, nodes.length - 1));
      else if (e.key === "ArrowUp" || e.key === "k") setSel((s) => Math.max(s - 1, 0));
      else if (e.key === "Enter" && node) void openShell(node);
      else return;
      e.preventDefault();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  });

  return (
    <div class="room">
      <header>
        <span class="brand">tunn.sh</span>
        <span class="muted">{` · room ${room.room} · this browser: ${room.me?.name ?? ""}`}</span>
        <span class="spacer" />
        <span class="muted small" title="Terminals are end-to-end encrypted between this browser and the node.">
          🔒 end-to-end encrypted terminals
        </span>
      </header>
      {isSafari && !standalone && (
        <div class="notice">
          Safari deletes this browser's key after 7 days without a visit. Add this page to the Dock / Home Screen
          (Share → Add to Home Screen) to keep it, or you'll need to pair again.
        </div>
      )}
      <div class="body">
        <nav class="nodes">
          <div class="head">NODES</div>
          {nodes.length === 0 && <div class="muted empty">No nodes yet. Connect one with <code>ssh {jump} connect | sh</code>.</div>}
          {nodes.map((n, i) => (
            <button
              type="button"
              key={n.name}
              class={"node" + (i === sel ? " sel" : "") + (n.online ? "" : " off")}
              onClick={() => {
                setSel(i);
                setActive(0);
              }}
              onDblClick={() => void openShell(n)}
            >
              <span class="dot">{n.online ? "●" : "○"}</span> {n.name}
            </button>
          ))}
        </nav>
        <section class="main">
          <div class="tabs">
            <button type="button" class={active === 0 ? "tab on" : "tab"} onClick={() => setActive(0)}>
              Overview
            </button>
            {tabs.map((t, i) => (
              <span key={t.id} class={active === t.id ? "tab on" : "tab"}>
                <button type="button" class="tablabel" onClick={() => setActive(t.id)} title={`alt+${i + 1}`}>
                  {t.node}
                </button>
                <button type="button" class="x" onClick={() => closeTab(t.id)} aria-label="close">
                  ×
                </button>
              </span>
            ))}
          </div>
          <div class="pane" style={{ display: active === 0 ? "block" : "none" }}>
            {node ? <Detail node={node} jump={jump} copy={copy} openShell={openShell} /> : null}
          </div>
          {tabs.map((t) => (
            <TerminalTab
              key={t.id}
              visible={active === t.id}
              relay={relay}
              device={device}
              node={t.node}
              hostKey={t.hostKey}
              shell={nodes.find((n) => n.name === t.node)?.shell}
              onClose={() => closeTab(t.id)}
            />
          ))}
        </section>
      </div>
      <footer>{flash || <span class="muted">↑/↓ select · enter open shell · alt+1…9 switch tabs · alt+0 overview</span>}</footer>
    </div>
  );
}

function Detail({
  node,
  jump,
  copy,
  openShell,
}: {
  node: Node;
  jump: string;
  copy: (s: string) => void;
  openShell: (n: Node) => void;
}) {
  const sshJ = `ssh -J ${jump} ${node.name}`;
  const fwd = (a: NodeApp) => `ssh -N -L ${a.port}:127.0.0.1:${a.port} -J ${jump} ${node.name}`;
  return (
    <div class="detail">
      <h2>
        {node.name}{" "}
        <span class={node.online ? "ok" : "muted"}>{node.online ? "● online" : "○ offline"}</span>{" "}
        {node.platform && <span class="muted">{node.platform}</span>}
      </h2>
      {node.online ? (
        <>
          <p>
            <button type="button" class="primary" onClick={() => openShell(node)}>
              Open shell
            </button>{" "}
            {node.shell ? (
              <span class="muted">
                runs <code>{node.shell}</code>
              </span>
            ) : (
              <span class="muted">login shell</span>
            )}
          </p>
          <table>
            <tbody>
              <tr>
                <th>ssh</th>
                <td>
                  <code>{sshJ}</code>
                </td>
                <td>
                  <button type="button" onClick={() => copy(sshJ)}>
                    copy
                  </button>
                </td>
              </tr>
              {(node.apps ?? []).map((a) => (
                <tr key={a.id + a.port}>
                  <th>
                    {a.id} {a.version}
                  </th>
                  <td>
                    <code>{fwd(a)}</code> <span class="muted">then http://localhost:{a.port}</span>
                  </td>
                  <td>
                    <button type="button" onClick={() => copy(fwd(a))}>
                      copy
                    </button>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
          {node.shell ? null : (
            <p class="muted small">
              A plain login shell ends when the tab closes or the connection drops. Nodes started with{" "}
              <code>connect --shell herdr</code> (or tmux) keep the session.
            </p>
          )}
        </>
      ) : (
        <p class="muted">
          Start it on {node.name}: <code>ssh {jump} connect | sh</code>
        </p>
      )}
    </div>
  );
}
