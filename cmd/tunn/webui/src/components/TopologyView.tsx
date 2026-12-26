import { useEffect, useMemo, useState } from "react";
import type {
  ExitStatus,
  PingResult,
  PingRouteResult,
  StatusReport,
} from "../api";
import { normalizePingKey } from "../store";
import {
  aggregateDialSessions,
  aggregateInboundSessions,
  formatExitPathHeadline,
  formatUptime,
  nodePanelUrl,
} from "../utils";
import { IsoTopologyMap, buildTopoNodeList } from "./IsoTopologyMap";
import { StatusLamp } from "./StatusLamp";

export interface TopologyViewProps {
  status: StatusReport | null;
  exitData: ExitStatus | null;
  pingResults: Record<string, PingResult>;
  pingBusyTargets: Record<string, boolean>;
  pingErrors: Record<string, string>;
  onPingNode: (target: string) => void;
}

const ROUTE_ORDER = ["direct-lan", "direct-wan", "peer-relay", "relay"];

function routeDisplayName(route: string, amp?: boolean): string {
  switch (route) {
    case "direct-lan":
      return "DIRECT LAN";
    case "direct-wan":
      return "DIRECT WAN";
    case "peer-relay":
      return amp ? "PEER AMP" : "PEER RELAY";
    case "relay":
      return "RELAY";
    default:
      return route.toUpperCase();
  }
}

function findRoute(
  result: PingResult,
  routeName: string,
): PingRouteResult | undefined {
  return result.routes?.find((r) => r.route === routeName);
}

export function TopologyView({
  status,
  exitData,
  pingResults,
  pingBusyTargets,
  pingErrors,
  onPingNode,
}: TopologyViewProps) {
  const localName = status?.node || "this-device";
  const relayHost = status?.device?.relay || status?.relay || "tunn.sh";
  const sessions = status?.device?.sessions ?? [];
  const inboundSessions = status?.inbound_sessions ?? [];

  const nodes = useMemo(
    () =>
      buildTopoNodeList(
        localName,
        status?.nat,
        exitData,
        sessions,
        inboundSessions,
      ),
    [localName, status?.nat, exitData, sessions, inboundSessions],
  );

  const [selectedName, setSelectedName] = useState<string | null>(null);

  const defaultNode =
    nodes.find((n) => n.isSelectedExit) ??
    nodes.find((n) => !n.isLocal) ??
    nodes[0] ??
    null;

  useEffect(() => {
    if (selectedName && nodes.some((n) => n.name === selectedName)) {
      return;
    }
    setSelectedName(defaultNode?.name ?? null);
  }, [nodes, selectedName, defaultNode]);

  const inspected =
    nodes.find((n) => n.name === selectedName) ?? defaultNode;
  const inspectedKey = inspected ? normalizePingKey(inspected.name) : "";
  const inspectedPing = inspectedKey ? pingResults[inspectedKey] : undefined;
  const inspectedBusy = Boolean(inspectedKey && pingBusyTargets[inspectedKey]);
  const inspectedErr = inspectedKey ? pingErrors[inspectedKey] : "";
  const inspectedDialBadges = useMemo(
    () =>
      inspected
        ? aggregateDialSessions(
            sessions.filter(
              (s) =>
                (s.target || "").toLowerCase() === inspected.name.toLowerCase(),
            ),
          )
        : [],
    [inspected, sessions],
  );
  const inspectedInboundBadges = useMemo(
    () =>
      inspected
        ? aggregateInboundSessions(
            inboundSessions.filter(
              (s) =>
                (s.peer || "").toLowerCase() === inspected.name.toLowerCase(),
            ),
          )
        : [],
    [inspected, inboundSessions],
  );

  // KPI computations
  const deviceRunning = Boolean(status?.device?.running);
  const proxyListen =
    exitData?.listen || status?.device?.exit?.listen || "127.0.0.1:22880";
  const exitPath = formatExitPathHeadline(exitData?.enabled, exitData?.status);
  const exitNodeLabel =
    exitData?.enabled && exitData.selected_node
      ? exitData.selected_node
      : "None";
  const relayCount = (exitData?.nodes ?? []).filter((n) => n.relay).length;
  const uptimeText = formatUptime(status?.since);

  return (
    <div className="tab-panel" id="panel-topology" role="tabpanel" aria-labelledby="tab-topology">
      {/* 4 Headline KPI Plates */}
      <div className="kpi-grid">
        <div className="kpi-plate">
          <span className="label">Local Proxy</span>
          <span className="kpi-value num" id="kpi-local-proxy">
            {deviceRunning ? proxyListen : status ? "STOPPED" : "—"}
          </span>
          <div className="kpi-sub">
            {deviceRunning ? (
              <>
                <span>{exitData?.enabled ? "*.tunn + exit" : "*.tunn"}</span>
                <span>·</span>
                <span>PAC {status?.device?.pac_state || "off"}</span>
              </>
            ) : (
              <StatusLamp variant="muted" label="inactive" compact />
            )}
          </div>
        </div>

        <div className="kpi-plate">
          <span className="label">Exit Path</span>
          <span className="kpi-value" id="kpi-exit-path">
            {exitPath.label}
          </span>
          <div className="kpi-sub">
            <StatusLamp
              variant={exitPath.variant}
              label={exitData?.enabled ? exitData.status || "active" : "standby"}
              compact
            />
          </div>
        </div>

        <div className="kpi-plate">
          <span className="label">Exit Node</span>
          <span className="kpi-value" id="kpi-exit-node">
            {exitNodeLabel}
          </span>
          <div className="kpi-sub">
            <span>
              {relayCount} relay-capable {relayCount === 1 ? "node" : "nodes"}
            </span>
          </div>
        </div>

        <div className="kpi-plate">
          <span className="label">Daemon</span>
          <span className="kpi-value num" id="kpi-daemon">
            {status?.running && status.pid
              ? `PID ${status.pid}`
              : status
                ? "STOPPED"
                : "—"}
          </span>
          <div className="kpi-sub">
            {uptimeText && <span>up {uptimeText}</span>}
            {status?.nat && (
              <>
                {uptimeText && <span>·</span>}
                <span>NAT {status.nat}</span>
              </>
            )}
            {!uptimeText && !status?.nat && (
              <span>{status?.mode || "none"}</span>
            )}
          </div>
        </div>
      </div>

      {/* Isometric Room Topology Map + Inspector Bar */}
      <section className="card" aria-labelledby="topology-heading">
        <div className="card-head topo-card-head">
          <div>
            <div className="title-row">
              <h2 id="topology-heading">Room Topology</h2>
              {status?.room && (
                <span className="code-pill">{status.room}</span>
              )}
              {sessions.length > 0 && inboundSessions.length > 0 ? (
                <span className="pill pill-info">
                  {sessions.length} out · {inboundSessions.length} in
                </span>
              ) : sessions.length > 0 ? (
                <span className="pill pill-info">
                  {sessions.length} active{" "}
                  {sessions.length === 1 ? "session" : "sessions"}
                </span>
              ) : inboundSessions.length > 0 ? (
                <span className="pill pill-ok">
                  {inboundSessions.length} inbound{" "}
                  {inboundSessions.length === 1 ? "session" : "sessions"}
                </span>
              ) : null}
            </div>
            <p className="hint">
              Active links only. Click any node plate to inspect metadata or run
              an on-demand four-route ping.
            </p>
          </div>
          <div className="topo-legend">
            <span className="legend-item">
              <span
                className="legend-swatch"
                style={{ background: "var(--kb-signal)" }}
              />
              Exit
            </span>
            <span className="legend-item">
              <span
                className="legend-swatch"
                style={{ background: "var(--kb-info)" }}
              />
              Dial Session
            </span>
            <span className="legend-item">
              <span
                className="legend-swatch"
                style={{ background: "var(--kb-ok)" }}
              />
              Inbound
            </span>
            <span className="legend-item">
              <svg
                className="legend-amp-swatch"
                width="28"
                height="12"
                viewBox="0 0 28 12"
                aria-hidden="true"
              >
                <line
                  x1="1"
                  y1="2"
                  x2="27"
                  y2="2"
                  stroke="currentColor"
                  strokeWidth="1.8"
                  strokeDasharray="4 3"
                />
                <line
                  x1="1"
                  y1="10"
                  x2="27"
                  y2="10"
                  stroke="currentColor"
                  strokeWidth="1.8"
                  strokeDasharray="4 3"
                />
                <path
                  d="M 4,9.5 L 8,2.5 M 11,9.5 L 15,2.5 M 18,9.5 L 22,2.5"
                  fill="none"
                  stroke="currentColor"
                  strokeWidth="1.4"
                  opacity="0.8"
                />
              </svg>
              AMP / Peer
            </span>
          </div>
        </div>

        <IsoTopologyMap
          localName={localName}
          localNat={status?.nat}
          relayHost={relayHost}
          nodes={nodes}
          exitData={exitData}
          sessions={sessions}
          inboundSessions={inboundSessions}
          selectedNode={inspected?.name ?? null}
          onSelectNode={setSelectedName}
        />

        {/* Inspector Bar below map */}
        {inspected && (
          <div className="inspector-bar" id="topo-inspector">
            <div className="inspector-head">
              <div className="inspector-identity">
                <span className="label">Inspector</span>
                <strong className="mono" id="inspector-node-name">
                  {inspected.name}
                </strong>
              </div>

              <div className="inspector-badges">
                <StatusLamp
                  variant={
                    inspected.status === "online"
                      ? "ok"
                      : inspected.status === "sleeping"
                        ? "warn"
                        : "muted"
                  }
                  label={inspected.isLocal ? "Local" : inspected.status}
                  compact
                />
                {inspected.platform && (
                  <span className="code-pill">{inspected.platform}</span>
                )}
                {inspected.nat && (
                  <span className="code-pill">NAT {inspected.nat}</span>
                )}
                {inspected.relay && (
                  <span className="pill pill-signal">Exit Capable</span>
                )}
                {inspectedDialBadges.map((g) => (
                  <span
                    className="pill pill-info"
                    key={`out-${g.key}`}
                    title={g.title}
                  >
                    {g.text}
                  </span>
                ))}
                {inspectedInboundBadges.map((g) => (
                  <span
                    className="pill pill-ok"
                    key={`in-${g.key}`}
                    title={g.title}
                  >
                    {g.text}
                  </span>
                ))}
              </div>

              {(() => {
                const panelUrl =
                  !inspected.isLocal && !inspected.isDevice
                    ? nodePanelUrl(inspected.name)
                    : null;
                const canPing =
                  !inspected.isLocal &&
                  !inspected.isDevice &&
                  inspected.canPing !== false;
                if (!panelUrl && !canPing) return null;
                return (
                  <div className="inspector-actions">
                    {panelUrl && (
                      <a
                        id="inspector-panel-link"
                        className="btn inspector-panel-link"
                        href={panelUrl}
                        target="_blank"
                        rel="noopener noreferrer"
                        title={panelUrl}
                      >
                        Panel :22879 ↗
                      </a>
                    )}
                    {canPing && (
                      <button
                        id="inspector-ping-btn"
                        type="button"
                        className="btn btn-primary"
                        disabled={inspectedBusy}
                        onClick={() => onPingNode(inspected.name)}
                      >
                        {inspectedBusy ? "Pinging…" : "Ping"}
                      </button>
                    )}
                  </div>
                );
              })()}
            </div>

            {inspected.note && (
              <p className="inspector-note" id="inspector-node-note">
                {inspected.note}
              </p>
            )}

            {inspectedErr && (
              <div className="alert alert-err" role="alert">
                {inspectedErr}
              </div>
            )}

            {inspectedPing && (
              <div className="ping-strip" id="inspector-ping-strip">
                {ROUTE_ORDER.map((routeKey) => {
                  const r = findRoute(inspectedPing, routeKey);
                  const st = r?.status || "skipped";
                  return (
                    <div
                      key={routeKey}
                      className="ping-cell"
                      data-route={routeKey}
                      data-status={st}
                    >
                      <span className="label">
                        {routeDisplayName(routeKey, r?.amp)}
                      </span>
                      <span className="mono num">
                        {st === "ok" && typeof r?.avg_ms === "number"
                          ? `${r.avg_ms.toFixed(1)} ms`
                          : st.toUpperCase()}
                      </span>
                      <span className="hint" style={{ margin: 0 }}>
                        {st === "ok" && typeof r?.min_ms === "number"
                          ? `min ${r.min_ms.toFixed(1)} · p95 ${(r.p95_ms ?? r.avg_ms ?? 0).toFixed(1)}`
                          : r?.detail || r?.error || "—"}
                      </span>
                    </div>
                  );
                })}
              </div>
            )}
          </div>
        )}
      </section>
    </div>
  );
}
