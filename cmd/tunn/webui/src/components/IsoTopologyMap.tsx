import { useId, type ReactNode } from "react";
import type {
  DialSessionRecord,
  ExitNodeInfo,
  ExitStatus,
  InboundSessionRecord,
} from "../api";
import { formatInboundBadge, formatRouteBadge, nodePanelUrl } from "../utils";
import {
  ISO_TILE_H,
  ISO_TILE_W,
  IsoStation,
  isoProject as iso,
  isoPts as pts,
  styleForNode,
  type IsoPt as Pt,
} from "./IsoBuildings";

export interface TopoNodeItem {
  name: string;
  status: string;
  platform?: string;
  nat?: string;
  note?: string;
  relay?: boolean;
  isLocal?: boolean;
  isSelectedExit?: boolean;
  isDevice?: boolean;
  canPing?: boolean;
}

export interface IsoTopologyMapProps {
  localName: string;
  localNat?: string;
  relayHost: string;
  nodes: TopoNodeItem[];
  exitData: ExitStatus | null;
  sessions: DialSessionRecord[];
  inboundSessions?: InboundSessionRecord[];
  selectedNode: string | null;
  onSelectNode: (name: string) => void;
}

function IsoPrism({
  u,
  v,
  hw,
  hd,
  h,
  topFill,
  leftFill,
  rightFill,
  stroke = "var(--kb-border)",
  strokeWidth = 1.5,
  cx,
  cy,
}: {
  u: number;
  v: number;
  hw: number;
  hd: number;
  h: number;
  topFill: string;
  leftFill: string;
  rightFill: string;
  stroke?: string;
  strokeWidth?: number;
  cx: number;
  cy: number;
}) {
  const t0 = iso(u - hw, v - hd, h, cx, cy);
  const t1 = iso(u + hw, v - hd, h, cx, cy);
  const t2 = iso(u + hw, v + hd, h, cx, cy);
  const t3 = iso(u - hw, v + hd, h, cx, cy);

  const b1 = iso(u + hw, v - hd, 0, cx, cy);
  const b2 = iso(u + hw, v + hd, 0, cx, cy);
  const b3 = iso(u - hw, v + hd, 0, cx, cy);

  return (
    <g>
      <polygon
        points={pts([t3, t2, b2, b3])}
        fill={leftFill}
        stroke={stroke}
        strokeWidth={strokeWidth}
        strokeLinejoin="round"
      />
      <polygon
        points={pts([t2, t1, b1, b2])}
        fill={rightFill}
        stroke={stroke}
        strokeWidth={strokeWidth}
        strokeLinejoin="round"
      />
      <polygon
        points={pts([t0, t1, t2, t3])}
        fill={topFill}
        stroke={stroke}
        strokeWidth={strokeWidth}
        strokeLinejoin="round"
      />
    </g>
  );
}

function offsetSegment(a: Pt, b: Pt, delta: number): [Pt, Pt] {
  const dx = b.x - a.x;
  const dy = b.y - a.y;
  const len = Math.hypot(dx, dy) || 1;
  const nx = (-dy / len) * delta;
  const ny = (dx / len) * delta;
  return [
    { x: a.x + nx, y: a.y + ny },
    { x: b.x + nx, y: b.y + ny },
  ];
}

function lineIntersect(a1: Pt, b1: Pt, a2: Pt, b2: Pt): Pt | null {
  const dx1 = b1.x - a1.x;
  const dy1 = b1.y - a1.y;
  const dx2 = b2.x - a2.x;
  const dy2 = b2.y - a2.y;
  const denom = dx1 * dy2 - dy1 * dx2;
  if (Math.abs(denom) < 1e-4) return null;
  const t = ((a2.x - a1.x) * dy2 - (a2.y - a1.y) * dx2) / denom;
  return { x: a1.x + t * dx1, y: a1.y + t * dy1 };
}

function offsetPolylinePts(points: Pt[], delta: number): Pt[] {
  if (points.length < 2) return points;
  const segs: [Pt, Pt][] = [];
  for (let i = 0; i < points.length - 1; i++) {
    segs.push(offsetSegment(points[i], points[i + 1], delta));
  }
  const out: Pt[] = [segs[0][0]];
  for (let i = 0; i < segs.length - 1; i++) {
    const corner = lineIntersect(segs[i][0], segs[i][1], segs[i + 1][0], segs[i + 1][1]);
    if (corner) {
      out.push(corner);
    } else {
      out.push(segs[i][1], segs[i + 1][0]);
    }
  }
  out.push(segs[segs.length - 1][1]);
  return out;
}

function offsetPolylinePath(points: Pt[], delta: number): string {
  if (points.length < 2) return "";
  return offsetPolylinePts(points, delta)
    .map((p, idx) => `${idx === 0 ? "M" : "L"} ${p.x.toFixed(1)} ${p.y.toFixed(1)}`)
    .join(" ");
}

function polylinePath(points: Pt[]): string {
  return points
    .map((p, idx) => `${idx === 0 ? "M" : "L"} ${p.x.toFixed(1)} ${p.y.toFixed(1)}`)
    .join(" ");
}

/**
 * Build diagonal `/ / / / /` hatch ticks inside the dual-lane channel between
 * the two outer dashed rails along an isometric grid polyline.
 */
function ampHatchTicksPath(
  points: Pt[],
  halfGap = 4.2,
  spacing = 10,
  slant = 3.5,
): string {
  if (points.length < 2) return "";
  const cmds: string[] = [];
  const margin = 12;

  for (let i = 0; i < points.length - 1; i++) {
    const a = points[i];
    const b = points[i + 1];
    const dx = b.x - a.x;
    const dy = b.y - a.y;
    const len = Math.hypot(dx, dy);
    if (len < margin * 2 + spacing) continue;

    const tx = dx / len;
    const ty = dy / len;
    const nx = -ty;
    const ny = tx;

    for (let d = margin; d <= len - margin; d += spacing) {
      const cx = a.x + tx * d;
      const cy = a.y + ty * d;
      const p1x = cx - tx * slant - nx * halfGap;
      const p1y = cy - ty * slant - ny * halfGap;
      const p2x = cx + tx * slant + nx * halfGap;
      const p2y = cy + ty * slant + ny * halfGap;
      cmds.push(
        `M ${p1x.toFixed(1)} ${p1y.toFixed(1)} L ${p2x.toFixed(1)} ${p2y.toFixed(1)}`,
      );
    }
  }

  return cmds.join(" ");
}

interface GridCoord {
  u: number;
  v: number;
}

/**
 * Route strictly along the 2:1 isometric grid axes (u, v) between two grid
 * intersections. Uses a single 90° isometric bend when both u and v differ.
 */
function routeOnGrid(
  from: GridCoord,
  to: GridCoord,
  uFirst = true,
): GridCoord[] {
  if (from.u === to.u || from.v === to.v) {
    return [from, to];
  }
  const corner: GridCoord = uFirst
    ? { u: to.u, v: from.v }
    : { u: from.u, v: to.v };
  return [from, corner, to];
}

function DualLaneLink({
  points,
  color,
  amp = false,
}: {
  points: Pt[];
  color: string;
  amp?: boolean;
}) {
  if (points.length < 2) return null;

  if (amp) {
    const halfGap = 4.5;
    const txPath = offsetPolylinePath(points, -halfGap);
    const rxPath = offsetPolylinePath(points, halfGap);
    const hatchPath = ampHatchTicksPath(points, halfGap - 0.6, 10, 3.5);
    return (
      <g>
        <path
          d={polylinePath(points)}
          fill="none"
          stroke={color}
          strokeWidth="12"
          strokeLinecap="round"
          strokeLinejoin="miter"
          className="link-amp-halo"
        />
        {hatchPath && (
          <path
            d={hatchPath}
            fill="none"
            stroke={color}
            strokeWidth="1.6"
            strokeLinecap="square"
            opacity="0.72"
            className="link-amp-hatch"
          />
        )}
        <path
          d={txPath}
          fill="none"
          stroke={color}
          strokeWidth="2.4"
          strokeLinecap="square"
          strokeLinejoin="miter"
          className="link-flow-tx-amp"
        />
        <path
          d={rxPath}
          fill="none"
          stroke={color}
          strokeWidth="2.4"
          strokeLinecap="square"
          strokeLinejoin="miter"
          opacity="0.78"
          className="link-flow-rx-amp"
        />
      </g>
    );
  }

  const txPath = offsetPolylinePath(points, -3.2);
  const rxPath = offsetPolylinePath(points, 3.2);

  return (
    <g>
      <path
        d={txPath}
        fill="none"
        stroke={color}
        strokeWidth="2.4"
        strokeLinecap="square"
        strokeLinejoin="miter"
        className="link-flow-tx"
      />
      <path
        d={rxPath}
        fill="none"
        stroke={color}
        strokeWidth="2.4"
        strokeLinecap="square"
        strokeLinejoin="miter"
        opacity="0.72"
        className="link-flow-rx"
      />
    </g>
  );
}

function assignRemotePositions(
  remotes: TopoNodeItem[],
  activeDialTargets: Set<string>,
): Map<string, { u: number; v: number }> {
  const pos = new Map<string, { u: number; v: number }>();
  const n = remotes.length;
  if (n === 0) return pos;

  // 1. Every station stands on an integer (u, v) grid intersection so all links
  //    route strictly along the 2:1 isometric lattice lines.
  // 2. Selected exit node sits at (4, 0), local at (0, 4), relay at (0, 0).
  // 3. Active dial targets take the direct -u arm (-3, 4) and +v arm (0, 7).
  const ordered = [...remotes].sort((a, b) => {
    if (a.isSelectedExit && !b.isSelectedExit) return -1;
    if (!a.isSelectedExit && b.isSelectedExit) return 1;
    const aDial = activeDialTargets.has(a.name.toLowerCase());
    const bDial = activeDialTargets.has(b.name.toLowerCase());
    if (aDial && !bDial) return -1;
    if (!aDial && bDial) return 1;
    const aSleep = a.status === "sleeping";
    const bSleep = b.status === "sleeping";
    if (!aSleep && bSleep) return -1;
    if (aSleep && !bSleep) return 1;
    return a.name.localeCompare(b.name);
  });

  const curatedSlots: GridCoord[] = [
    { u: 4, v: 0 }, // Right diamond vertex (exit node)
    { u: -3, v: 4 }, // Top-left arm (-u from local)
    { u: 0, v: 7 }, // Bottom-left arm (+v from local)
    { u: 4, v: -3 }, // Top-right arm (-v from exit)
    { u: 7, v: 0 }, // Bottom-right arm (+u from exit)
    { u: -3, v: 7 }, // Far bottom-left
    { u: 7, v: -3 }, // Far top-right
  ];

  ordered.forEach((node, idx) => {
    if (idx < curatedSlots.length) {
      pos.set(node.name.toLowerCase(), curatedSlots[idx]);
    } else {
      const extra = idx - curatedSlots.length;
      const side = extra % 2 === 0 ? 1 : -1;
      const step = Math.floor(extra / 2) + 1;
      pos.set(node.name.toLowerCase(), {
        u: side > 0 ? 7 + step * 2 : -3 - step * 2,
        v: side > 0 ? step * 2 : 4 + step * 2,
      });
    }
  });
  return pos;
}

export function buildTopoNodeList(
  localName: string,
  localNat: string | undefined,
  exitData: ExitStatus | null,
  sessions: DialSessionRecord[],
  inboundSessions: InboundSessionRecord[] = [],
): TopoNodeItem[] {
  const localKey = localName.toLowerCase();
  const selectedExitKey = (exitData?.selected_node || "").toLowerCase();

  const byKey = new Map<string, TopoNodeItem>();
  const rawNodes: ExitNodeInfo[] = Array.isArray(exitData?.nodes)
    ? exitData.nodes
    : [];

  for (const n of rawNodes) {
    if (!n?.name) continue;
    const k = n.name.toLowerCase();
    if (k === localKey) continue;
    byKey.set(k, {
      name: n.name,
      status: n.status || "offline",
      platform: n.platform,
      nat: n.nat,
      note: n.note,
      relay: n.relay,
      isSelectedExit: Boolean(exitData?.enabled && k === selectedExitKey),
    });
  }

  // Ensure any active dial target or selected exit node appears even if not in nodes cache yet.
  for (const s of sessions) {
    const k = s.target.toLowerCase();
    if (!k || k === localKey || byKey.has(k)) continue;
    byKey.set(k, {
      name: s.target,
      status: "online",
      isSelectedExit: Boolean(exitData?.enabled && k === selectedExitKey),
    });
  }
  if (exitData?.enabled && exitData.selected_node) {
    const k = exitData.selected_node.toLowerCase();
    if (k !== localKey && !byKey.has(k)) {
      byKey.set(k, {
        name: exitData.selected_node,
        status: "online",
        relay: true,
        isSelectedExit: true,
      });
    }
  }

  // Ensure any active inbound peer (such as a client device or unknown peer not in exitData.nodes) appears.
  for (const s of inboundSessions) {
    const k = (s.peer || "").toLowerCase();
    if (!k || k === localKey || byKey.has(k)) continue;
    const isDevice = s.peer_kind === "device";
    byKey.set(k, {
      name: s.peer,
      status: "online",
      platform: isDevice ? "device" : undefined,
      isDevice,
      canPing: s.peer_kind === "node",
    });
  }

  return [
    {
      name: localName,
      status: "online",
      nat: localNat,
      isLocal: true,
    },
    ...Array.from(byKey.values()),
  ];
}

export function IsoTopologyMap({
  localName,
  relayHost,
  nodes,
  exitData,
  sessions,
  inboundSessions = [],
  selectedNode,
  onSelectNode,
}: IsoTopologyMapProps) {
  const gridPatternId = `topo-iso-grid-${useId().replace(/[^a-zA-Z0-9_-]/g, "")}`;
  const remotes = nodes.filter((n) => !n.isLocal);
  const activeTargets = new Set<string>([
    ...sessions.map((s) => (s.target || "").toLowerCase()).filter(Boolean),
    ...inboundSessions.map((s) => (s.peer || "").toLowerCase()).filter(Boolean),
  ]);
  const remotePos = assignRemotePositions(remotes, activeTargets);

  const relayCoord: GridCoord = { u: 0, v: 0 };
  const localCoord: GridCoord = { u: 0, v: 4 };

  const cx = 440;
  const cy = 76;

  const relayBase = iso(relayCoord.u, relayCoord.v, 0, cx, cy);
  const relayTop = iso(relayCoord.u, relayCoord.v, 1.55, cx, cy);
  const gridPt = (c: GridCoord) => iso(c.u, c.v, 0.06, cx, cy);
  const relayUsedByDial = sessions.some(
    (s) => s.route === "relay" || !s.route,
  );
  const relayUsedByInbound = inboundSessions.some(
    (s) => s.route === "relay" || !s.route,
  );
  const relayActive = relayUsedByDial || relayUsedByInbound;

  // Active exit link (only when exit is enabled & has selected_node)
  const exitTargetKey =
    exitData?.enabled && exitData.selected_node
      ? exitData.selected_node.toLowerCase()
      : "";
  const exitTargetCoord = exitTargetKey ? remotePos.get(exitTargetKey) : undefined;
  const exitIsAmp =
    exitData?.status === "peer-relay" || exitData?.status === "amp";
  const exitIsDirect =
    exitData?.status === "direct" ||
    exitData?.status === "direct-lan" ||
    exitData?.status === "direct-wan";

  // Deduplicate dial sessions by target (keep most recent)
  const sessionsByTarget = new Map<string, DialSessionRecord>();
  for (const s of sessions) {
    const k = s.target.toLowerCase();
    if (!sessionsByTarget.has(k)) {
      sessionsByTarget.set(k, s);
    }
  }

  // Deduplicate inbound sessions by peer (keep most recent)
  const inboundByPeer = new Map<string, InboundSessionRecord>();
  for (const s of inboundSessions) {
    const k = (s.peer || "").toLowerCase();
    if (k && !inboundByPeer.has(k)) {
      inboundByPeer.set(k, s);
    }
  }

  // Build active link elements (all strictly routed along integer grid lines).
  // Route type (direct vs AMP/peer-relay) is communicated via line styling
  // (glowing dash-dot halo vs crisp dashes) + <title> tooltips instead of
  // floating text boxes on the map.
  const routeCoords: GridCoord[] = [];
  const outboundTargets = new Set<string>();
  let exitLinkEl: ReactNode = null;
  if (exitTargetCoord && (exitIsDirect || exitIsAmp || exitData?.enabled)) {
    outboundTargets.add(exitTargetKey);
    const exitGridRoute = routeOnGrid(localCoord, exitTargetCoord, true);
    routeCoords.push(...exitGridRoute);
    const exitPts = exitGridRoute.map(gridPt);
    const routeLabel = exitIsAmp
      ? "VIA AMP · UDP"
      : exitIsDirect
        ? "DIRECT QUIC"
        : (exitData?.status || "EXIT").toUpperCase();
    exitLinkEl = (
      <g
        data-testid="topo-exit-link"
        data-route={exitIsAmp ? "amp" : "direct"}
        aria-label={routeLabel}
      >
        <title>{routeLabel}</title>
        <DualLaneLink
          points={exitPts}
          color="var(--kb-signal)"
          amp={exitIsAmp}
        />
      </g>
    );
  }

  const dialLinkEls: ReactNode[] = [];
  Array.from(sessionsByTarget.values()).forEach((sess) => {
    const targetKey = sess.target.toLowerCase();
    const coord = remotePos.get(targetKey);
    if (!coord) return;
    outboundTargets.add(targetKey);
    const routeLabel = formatRouteBadge(sess.route, sess.amp);
    const linkKey = `dial-${sess.pid}-${sess.target}`;

    if (sess.route === "relay" || !sess.route) {
      const leg1 = routeOnGrid(localCoord, relayCoord, false);
      const leg2 = routeOnGrid(relayCoord, coord, true);
      const fullRoute = [...leg1, ...leg2.slice(1)];
      routeCoords.push(...fullRoute);
      const pts2 = fullRoute.map(gridPt);
      dialLinkEls.push(
        <g
          key={linkKey}
          data-testid={`topo-dial-link-${sess.target}`}
          data-route="relay"
          aria-label={routeLabel}
        >
          <title>{routeLabel}</title>
          <DualLaneLink points={pts2} color="var(--kb-info)" />
        </g>,
      );
      return;
    }

    const isPeerRelay = sess.route === "peer-relay";
    const gridRoute = routeOnGrid(localCoord, coord, true);
    routeCoords.push(...gridRoute);
    const dialPts = gridRoute.map(gridPt);

    dialLinkEls.push(
      <g
        key={linkKey}
        data-testid={`topo-dial-link-${sess.target}`}
        data-route={isPeerRelay ? "amp" : "direct"}
        aria-label={routeLabel}
      >
        <title>{routeLabel}</title>
        <DualLaneLink
          points={dialPts}
          color="var(--kb-info)"
          amp={isPeerRelay}
        />
      </g>,
    );
  });

  const inboundLinkEls: ReactNode[] = [];
  Array.from(inboundByPeer.values()).forEach((sess) => {
    const peerKey = (sess.peer || "").toLowerCase();
    const coord = remotePos.get(peerKey);
    if (!coord) return;
    const routeLabel = formatInboundBadge(sess.service, sess.route);
    const linkKey = `inbound-${sess.id}-${sess.peer}`;
    const hasOutbound = outboundTargets.has(peerKey);

    if (sess.route === "relay" || !sess.route) {
      const leg1 = routeOnGrid(coord, relayCoord, !hasOutbound);
      const leg2 = routeOnGrid(relayCoord, localCoord, false);
      const fullRoute = [...leg1, ...leg2.slice(1)];
      routeCoords.push(...fullRoute);
      const pts2 = fullRoute.map(gridPt);
      inboundLinkEls.push(
        <g
          key={linkKey}
          data-testid={`topo-inbound-link-${sess.peer}`}
          data-route="relay"
          data-service={sess.service}
          data-bend={hasOutbound ? "alt" : "primary"}
          aria-label={routeLabel}
        >
          <title>{routeLabel}</title>
          <DualLaneLink points={pts2} color="var(--kb-ok)" />
        </g>,
      );
      return;
    }

    const isPeerRelay = sess.route === "peer-relay";
    // Always route direct/peer-relay inbound links along the primary grid bend
    // (uFirst = true) so they never pass through the relay tower at (0, 0).
    // When an outbound link also targets this peer, offset the inbound channel
    // laterally so both links remain clearly visible — even on collinear arms.
    const gridRoute = routeOnGrid(localCoord, coord, true);
    routeCoords.push(...gridRoute);
    const basePts = gridRoute.map(gridPt);
    const inboundPts = hasOutbound ? offsetPolylinePts(basePts, 14) : basePts;

    inboundLinkEls.push(
      <g
        key={linkKey}
        data-testid={`topo-inbound-link-${sess.peer}`}
        data-route={isPeerRelay ? "amp" : "direct"}
        data-service={sess.service}
        data-bend={hasOutbound ? "alt" : "primary"}
        aria-label={routeLabel}
      >
        <title>{routeLabel}</title>
        <DualLaneLink
          points={inboundPts}
          color="var(--kb-ok)"
          amp={isPeerRelay}
        />
      </g>,
    );
  });

  const remoteLinkW = 24;
  const remoteMeta = new Map<
    string,
    { metaLine: string; panelUrl: string | null; textW: number; plateW: number }
  >();
  for (const node of remotes) {
    const isOnline = node.status === "online";
    const isSleeping = node.status === "sleeping";
    const metaParts: string[] = [];
    if (node.platform) metaParts.push(node.platform);
    if (node.nat) metaParts.push(node.nat);
    if (isSleeping) metaParts.push("sleeping");
    else if (!isOnline) metaParts.push(node.status || "offline");
    const metaLine = metaParts.join(" · ") || (node.relay ? "relay" : "node");
    const panelUrl =
      !node.isLocal && !node.isDevice ? nodePanelUrl(node.name) : null;
    const textW = Math.max(
      112,
      Math.max(node.name.length * 7.2, metaLine.length * 5.8) + 20,
    );
    const plateW = panelUrl ? textW + remoteLinkW : textW;
    remoteMeta.set(node.name.toLowerCase(), {
      metaLine,
      panelUrl,
      textW,
      plateW,
    });
  }

  // Compute viewBox bounds dynamically across all stations, nameplates, and grid routes
  const allCoords = [
    relayCoord,
    localCoord,
    ...Array.from(remotePos.values()),
    ...routeCoords,
  ];
  let minX = Infinity;
  let maxX = -Infinity;
  let minY = Infinity;
  let maxY = -Infinity;
  for (const c of allCoords) {
    const pt = iso(c.u, c.v, 0, cx, cy);
    minX = Math.min(minX, pt.x - 95);
    maxX = Math.max(maxX, pt.x + 95);
    minY = Math.min(minY, pt.y - 72);
    maxY = Math.max(maxY, pt.y + 72);
  }
  for (const node of remotes) {
    const key = node.name.toLowerCase();
    const coord = remotePos.get(key);
    const rm = remoteMeta.get(key);
    if (!coord || !rm) continue;
    const pt = iso(coord.u, coord.v, 0, cx, cy);
    const halfPlate = rm.plateW / 2 + 12;
    minX = Math.min(minX, pt.x - halfPlate);
    maxX = Math.max(maxX, pt.x + halfPlate);
  }
  const vbMinX = Math.floor(minX);
  const vbMinY = Math.floor(Math.min(0, minY));
  const vbWidth = Math.ceil(maxX - vbMinX);
  const vbHeight = Math.ceil(maxY - vbMinY);

  return (
    <div className="topo-stage tx-dots">
      <svg
        className="topo-svg"
        viewBox={`${vbMinX} ${vbMinY} ${vbWidth} ${vbHeight}`}
        role="img"
        aria-label="Isometric room topology map"
      >
        <defs>
          <pattern
            id={gridPatternId}
            patternUnits="userSpaceOnUse"
            x={cx - ISO_TILE_W}
            y={cy}
            width={ISO_TILE_W * 2}
            height={ISO_TILE_H * 2}
          >
            <path
              d={`M ${ISO_TILE_W},0 L ${ISO_TILE_W * 2},${ISO_TILE_H} L ${ISO_TILE_W},${ISO_TILE_H * 2} L 0,${ISO_TILE_H} Z`}
              fill="none"
              stroke="var(--kb-iso-grid)"
              strokeWidth="1"
            />
          </pattern>
        </defs>

        {/* Infinite 2:1 Isometric Lattice Floor */}
        <rect
          x={vbMinX - 2000}
          y={vbMinY - 2000}
          width={vbWidth + 4000}
          height={vbHeight + 4000}
          fill={`url(#${gridPatternId})`}
          opacity="0.65"
        />

        {/* Top TUNN.SH · RELAY Tower */}
        <g data-testid="topo-relay-tower">
          <IsoPrism
            u={relayCoord.u}
            v={relayCoord.v}
            hw={0.56}
            hd={0.56}
            h={0.35}
            topFill="var(--kb-iso-top)"
            leftFill="var(--kb-iso-left)"
            rightFill="var(--kb-iso-right)"
            cx={cx}
            cy={cy}
          />
          <IsoPrism
            u={relayCoord.u}
            v={relayCoord.v}
            hw={0.32}
            hd={0.32}
            h={1.45}
            topFill="var(--kb-iso-tower-top)"
            leftFill="var(--kb-iso-tower-left)"
            rightFill="var(--kb-iso-tower-right)"
            cx={cx}
            cy={cy}
          />
          <line
            x1={relayTop.x}
            y1={relayTop.y + 4}
            x2={relayTop.x}
            y2={relayTop.y - 12}
            stroke="var(--kb-border)"
            strokeWidth="1.5"
          />
          <circle
            cx={relayTop.x}
            cy={relayTop.y - 14}
            r="4.2"
            fill={relayUsedByDial ? "var(--kb-info)" : "var(--kb-ok)"}
            stroke="var(--kb-ink)"
            strokeWidth="1"
          />
          <rect
            x={relayBase.x - 62}
            y={relayBase.y + 22}
            width="124"
            height="30"
            rx="2"
            fill="var(--kb-surface)"
            stroke="var(--kb-border)"
            strokeWidth="1"
          />
          <text
            x={relayBase.x}
            y={relayBase.y + 35}
            textAnchor="middle"
            fill="var(--kb-ink)"
            fontFamily="var(--font-display)"
            fontSize="10.5"
            fontWeight="700"
            letterSpacing="0.08em"
          >
            TUNN.SH · RELAY
          </text>
          <text
            x={relayBase.x}
            y={relayBase.y + 47}
            textAnchor="middle"
            fill={
              relayUsedByDial
                ? "var(--kb-info)"
                : relayUsedByInbound
                  ? "var(--kb-ok)"
                  : "var(--kb-ink-muted)"
            }
            fontFamily="var(--font-mono)"
            fontSize="9"
          >
            {relayActive ? "ssh relay active" : relayHost}
          </text>
        </g>

        {/* Active Exit Link (Signal Orange, dual-lane TX/RX) */}
        {exitLinkEl}

        {/* Active `tunn dial` Sessions (Info Blue, dual-lane TX/RX) */}
        {dialLinkEls}

        {/* Active Inbound Sessions (Emerald Green, dual-lane TX/RX) */}
        {inboundLinkEls}

        {/* Local Node Plate (YOU) */}
        {(() => {
          const localItem = nodes.find((n) => n.isLocal);
          const isSelected =
            selectedNode?.toLowerCase() === localName.toLowerCase();
          const base = iso(localCoord.u, localCoord.v, 0, cx, cy);
          const meta = [localItem?.nat, "YOU"].filter(Boolean).join(" · ");
          const plateW = Math.max(116, localName.length * 7.2 + 24);
          return (
            <g
              className="topo-node-hit"
              role="button"
              tabIndex={0}
              aria-label={`Inspect local node ${localName}`}
              onClick={() => onSelectNode(localName)}
              onKeyDown={(e) => {
                if (e.key === "Enter" || e.key === " ") {
                  e.preventDefault();
                  onSelectNode(localName);
                }
              }}
            >
              {(() => {
                const st = styleForNode(localName);
                return (
                  <IsoStation
                    variant={st.variant}
                    tint={st.tint}
                    u={localCoord.u}
                    v={localCoord.v}
                    isSelected={isSelected}
                    dotColor="var(--kb-ok)"
                    cx={cx}
                    cy={cy}
                  />
                );
              })()}
              <rect
                x={base.x - plateW / 2}
                y={base.y + 24}
                width={plateW}
                height="30"
                rx="2"
                fill="var(--kb-surface)"
                stroke={isSelected ? "var(--kb-signal)" : "var(--kb-border)"}
                strokeWidth="1"
              />
              <text
                x={base.x}
                y={base.y + 37}
                textAnchor="middle"
                fill="var(--kb-ink)"
                fontFamily="var(--font-mono)"
                fontSize="11"
                fontWeight="600"
              >
                {localName}
              </text>
              <text
                x={base.x}
                y={base.y + 49}
                textAnchor="middle"
                fill="var(--kb-ink-muted)"
                fontFamily="var(--font-display)"
                fontSize="9.5"
                fontWeight="700"
                letterSpacing="0.08em"
              >
                {meta.toUpperCase()}
              </text>
            </g>
          );
        })()}

        {/* Remote Room Nodes */}
        {remotes.map((node) => {
          const coord = remotePos.get(node.name.toLowerCase());
          if (!coord) return null;
          const base = iso(coord.u, coord.v, 0, cx, cy);
          const isSelected =
            selectedNode?.toLowerCase() === node.name.toLowerCase();
          const isOnline = node.status === "online";
          const isSleeping = node.status === "sleeping";
          const dotColor = node.isSelectedExit
            ? "var(--kb-signal)"
            : isOnline
              ? "var(--kb-ok)"
              : isSleeping
                ? "var(--kb-warn)"
                : "var(--kb-ink-muted)";

          const rm = remoteMeta.get(node.name.toLowerCase())!;
          const { metaLine, panelUrl, textW, plateW } = rm;
          const plateX = base.x - plateW / 2;
          const plateY = base.y + 22;
          const textCenterX = panelUrl ? plateX + textW / 2 : base.x;
          const linkX = plateX + textW;
          const plateStroke =
            isSelected || node.isSelectedExit
              ? "var(--kb-signal)"
              : "var(--kb-border)";

          return (
            <g
              key={node.name}
              className="topo-node-hit"
              role="button"
              tabIndex={0}
              opacity={isSleeping ? 0.62 : 1}
              aria-label={`Inspect node ${node.name}`}
              onClick={() => onSelectNode(node.name)}
              onKeyDown={(e) => {
                if (e.key === "Enter" || e.key === " ") {
                  e.preventDefault();
                  onSelectNode(node.name);
                }
              }}
            >
              {(() => {
                const st = styleForNode(node.name);
                return (
                  <IsoStation
                    variant={st.variant}
                    tint={st.tint}
                    u={coord.u}
                    v={coord.v}
                    isSelected={isSelected}
                    isExit={node.isSelectedExit}
                    isSleeping={isSleeping}
                    dotColor={dotColor}
                    cx={cx}
                    cy={cy}
                  />
                );
              })()}
              <rect
                x={plateX}
                y={plateY}
                width={plateW}
                height="30"
                rx="2"
                fill="var(--kb-surface)"
                stroke={plateStroke}
                strokeWidth="1"
              />
              <text
                x={textCenterX}
                y={base.y + 35}
                textAnchor="middle"
                fill="var(--kb-ink)"
                fontFamily="var(--font-mono)"
                fontSize="11"
                fontWeight="600"
              >
                {node.name}
              </text>
              <text
                x={textCenterX}
                y={base.y + 47}
                textAnchor="middle"
                fill={node.isSelectedExit ? "var(--kb-signal)" : "var(--kb-ink-muted)"}
                fontFamily="var(--font-mono)"
                fontSize="9"
              >
                {metaLine}
              </text>
              {panelUrl && (
                <a
                  href={panelUrl}
                  target="_blank"
                  rel="noopener noreferrer"
                  className="topo-node-link"
                  aria-label={`Open ${node.name} control panel (${panelUrl})`}
                  onClick={(e) => e.stopPropagation()}
                  onKeyDown={(e) => e.stopPropagation()}
                >
                  <title>{`Open ${node.name} control panel (${panelUrl})`}</title>
                  <rect
                    className="topo-node-link-bg"
                    x={linkX + 0.5}
                    y={plateY + 0.5}
                    width={remoteLinkW - 1}
                    height="29"
                    rx="1.5"
                  />
                  <line
                    x1={linkX}
                    y1={plateY + 0.5}
                    x2={linkX}
                    y2={plateY + 29.5}
                    stroke={plateStroke}
                    strokeWidth="1"
                    opacity="0.45"
                  />
                  <text
                    className="topo-node-link-icon"
                    x={linkX + remoteLinkW / 2}
                    y={plateY + 19}
                    textAnchor="middle"
                    fontFamily="var(--font-display)"
                    fontSize="12"
                    fontWeight="700"
                    aria-hidden="true"
                  >
                    ↗
                  </text>
                </a>
              )}
            </g>
          );
        })}

      </svg>
    </div>
  );
}
