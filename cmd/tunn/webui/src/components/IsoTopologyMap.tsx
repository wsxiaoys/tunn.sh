import type { DialSessionRecord, ExitNodeInfo, ExitStatus } from "../api";
import { formatRouteBadge } from "../utils";

export interface TopoNodeItem {
  name: string;
  status: string;
  platform?: string;
  nat?: string;
  note?: string;
  relay?: boolean;
  isLocal?: boolean;
  isSelectedExit?: boolean;
}

export interface IsoTopologyMapProps {
  localName: string;
  localNat?: string;
  relayHost: string;
  nodes: TopoNodeItem[];
  exitData: ExitStatus | null;
  sessions: DialSessionRecord[];
  selectedNode: string | null;
  onSelectNode: (name: string) => void;
}

interface Pt {
  x: number;
  y: number;
}

const TILE_W = 54;
const TILE_H = 27; // Exact 2:1 isometric projection
const ELEV = 22;

function iso(u: number, v: number, z = 0, cx = 420, cy = 82): Pt {
  return {
    x: cx + (u - v) * TILE_W,
    y: cy + (u + v) * TILE_H - z * ELEV,
  };
}

function pts(points: Pt[]): string {
  return points.map((p) => `${p.x.toFixed(1)},${p.y.toFixed(1)}`).join(" ");
}

function hashNodeName(name: string): number {
  let h = 2166136261;
  const s = name.toLowerCase();
  for (let i = 0; i < s.length; i++) {
    h ^= s.charCodeAt(i);
    h = Math.imul(h, 16777619);
  }
  return h >>> 0;
}

const NODE_TINTS = [
  "var(--kb-node-tint-0)",
  "var(--kb-node-tint-1)",
  "var(--kb-node-tint-2)",
  "var(--kb-node-tint-3)",
  "var(--kb-node-tint-4)",
  "var(--kb-node-tint-5)",
] as const;

function IsoBoxZ({
  u,
  v,
  hw,
  hd,
  z0,
  h,
  topFill,
  leftFill,
  rightFill,
  stroke = "var(--kb-border)",
  strokeWidth = 1.3,
  cx,
  cy,
}: {
  u: number;
  v: number;
  hw: number;
  hd: number;
  z0: number;
  h: number;
  topFill: string;
  leftFill: string;
  rightFill: string;
  stroke?: string;
  strokeWidth?: number;
  cx: number;
  cy: number;
}) {
  const z1 = z0 + h;
  const t0 = iso(u - hw, v - hd, z1, cx, cy);
  const t1 = iso(u + hw, v - hd, z1, cx, cy);
  const t2 = iso(u + hw, v + hd, z1, cx, cy);
  const t3 = iso(u - hw, v + hd, z1, cx, cy);

  const b1 = iso(u + hw, v - hd, z0, cx, cy);
  const b2 = iso(u + hw, v + hd, z0, cx, cy);
  const b3 = iso(u - hw, v + hd, z0, cx, cy);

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

const VARIANT_COUNT = 8;

interface StationStyle {
  variant: number;
  tint: string;
}

/**
 * Deterministically assigns each node a unique building silhouette (up to 8)
 * and unique soft identity tint (up to 6) within the current room, starting
 * from each node's name hash and linear-probing to eliminate birthday-paradox
 * duplicates in typical rooms.
 */
function assignStationStyles(nodes: TopoNodeItem[]): Map<string, StationStyle> {
  const result = new Map<string, StationStyle>();
  const usedVariants = new Set<number>();
  const usedTints = new Set<number>();

  // Deterministic order: local node first, then online peers alphabetically, then sleeping.
  const ordered = [...nodes].sort((a, b) => {
    if (a.isLocal && !b.isLocal) return -1;
    if (!a.isLocal && b.isLocal) return 1;
    const aSleep = a.status === "sleeping";
    const bSleep = b.status === "sleeping";
    if (!aSleep && bSleep) return -1;
    if (aSleep && !bSleep) return 1;
    return a.name.toLowerCase().localeCompare(b.name.toLowerCase());
  });

  for (const node of ordered) {
    const key = node.name.toLowerCase();
    const h = hashNodeName(key);
    let variant = h % VARIANT_COUNT;
    if (usedVariants.size < VARIANT_COUNT) {
      while (usedVariants.has(variant)) {
        variant = (variant + 1) % VARIANT_COUNT;
      }
    }
    usedVariants.add(variant);

    let tintIdx = (h >>> 3) % NODE_TINTS.length;
    if (usedTints.size < NODE_TINTS.length) {
      while (usedTints.has(tintIdx)) {
        tintIdx = (tintIdx + 1) % NODE_TINTS.length;
      }
    }
    usedTints.add(tintIdx);

    result.set(key, { variant, tint: NODE_TINTS[tintIdx] });
  }
  return result;
}

/**
 * Renders one of 8 rich Kitbash architectural isometric structures:
 *   0: sawtooth-hall  — pitched sawtooth roof with lit skylight bays + chimney + bay door
 *   1: server-hall    — flat plant hall with twin roof cooling fans + louvered vents
 *   2: silo-tank      — isometric cylindrical tank with rib rings + front level gauge
 *   3: control-tower  — multi-floor observation tower with horizontal window bands + mast
 *   4: gantry-press   — twin-pillar portal frame + overhead crossbeam + central press head
 *   5: comms-bunker   — stepped bunker + angled parabolic dish + beacon mast
 *   6: radar-dome     — geodesic radome sphere on octagonal base deck
 *   7: substation     — transformer bay with vertical cooling fins + twin HV insulators
 */
function IsoStation({
  variant,
  tint,
  u,
  v,
  isSelected,
  isExit,
  isSleeping,
  dotColor,
  cx,
  cy,
}: {
  variant: number;
  tint: string;
  u: number;
  v: number;
  isSelected: boolean;
  isExit?: boolean;
  isSleeping?: boolean;
  dotColor: string;
  cx: number;
  cy: number;
}) {
  const ringRing = [
    iso(u - 0.86, v - 0.86, 0, cx, cy),
    iso(u + 0.86, v - 0.86, 0, cx, cy),
    iso(u + 0.86, v + 0.86, 0, cx, cy),
    iso(u - 0.86, v + 0.86, 0, cx, cy),
  ];

  // Sleeping nodes render as a sleek flat dashed ground pad
  if (isSleeping) {
    const pad = [
      iso(u - 0.58, v - 0.58, 0, cx, cy),
      iso(u + 0.58, v - 0.58, 0, cx, cy),
      iso(u + 0.58, v + 0.58, 0, cx, cy),
      iso(u - 0.58, v + 0.58, 0, cx, cy),
    ];
    return (
      <g data-station-variant="sleeping">
        {isSelected && (
          <polygon
            points={pts(ringRing)}
            fill="none"
            stroke="var(--kb-signal)"
            strokeWidth="1.8"
            strokeDasharray="4 3"
          />
        )}
        <polygon
          points={pts(pad)}
          fill="var(--kb-surface-muted)"
          stroke="var(--kb-border)"
          strokeWidth="1.2"
          strokeDasharray="3 3"
        />
      </g>
    );
  }

  const plinthH = 0.22;
  const plinthStroke = isExit ? "var(--kb-signal)" : "var(--kb-border)";
  const plinth = (
    <>
      {isSelected && (
        <polygon
          points={pts(ringRing)}
          fill="none"
          stroke="var(--kb-signal)"
          strokeWidth="2"
          strokeDasharray="5 3"
        />
      )}
      <IsoBoxZ
        u={u}
        v={v}
        hw={0.68}
        hd={0.68}
        z0={0}
        h={plinthH}
        topFill="var(--kb-iso-top)"
        leftFill="var(--kb-iso-left)"
        rightFill="var(--kb-iso-right)"
        stroke={plinthStroke}
        strokeWidth={isExit ? 1.6 : 1.25}
        cx={cx}
        cy={cy}
      />
    </>
  );

  if (variant === 0) {
    // 0: Sawtooth Factory Hall (2 pitched sawtooth roof bays + chimney + front roll-up door)
    const wallH = 0.68;
    const zTop = plinthH + wallH;
    const rise = 0.34;
    const hw = 0.5;
    const hd = 0.44;
    // Two sawtooth bays along u
    const bayEls = [0, 1].map((i) => {
      const u0 = u - hw + i * hw;
      const u1 = u0 + hw;
      // Sloped roof back (from u0,zTop to u1,zTop+rise)
      const slope = [
        iso(u0, v - hd, zTop, cx, cy),
        iso(u1, v - hd, zTop + rise, cx, cy),
        iso(u1, v + hd, zTop + rise, cx, cy),
        iso(u0, v + hd, zTop, cx, cy),
      ];
      // Lit vertical skylight glazing face at u1
      const glaze = [
        iso(u1, v - hd, zTop + rise, cx, cy),
        iso(u1, v + hd, zTop + rise, cx, cy),
        iso(u1, v + hd, zTop, cx, cy),
        iso(u1, v - hd, zTop, cx, cy),
      ];
      // Front gable triangle at v + hd
      const gable = [
        iso(u0, v + hd, zTop, cx, cy),
        iso(u1, v + hd, zTop + rise, cx, cy),
        iso(u1, v + hd, zTop, cx, cy),
      ];
      return (
        <g key={i}>
          <polygon points={pts(slope)} fill="var(--kb-iso-top)" stroke="var(--kb-border)" strokeWidth="1.2" strokeLinejoin="round" />
          <polygon points={pts(glaze)} fill={tint} stroke="var(--kb-border)" strokeWidth="1.2" strokeLinejoin="round" />
          <polygon points={pts(gable)} fill="var(--kb-iso-left)" stroke="var(--kb-border)" strokeWidth="1.2" strokeLinejoin="round" />
        </g>
      );
    });
    // Roll-up bay door on front-left face
    const door = [
      iso(u - 0.16, v + hd, plinthH + 0.44, cx, cy),
      iso(u + 0.16, v + hd, plinthH + 0.44, cx, cy),
      iso(u + 0.16, v + hd, plinthH, cx, cy),
      iso(u - 0.16, v + hd, plinthH, cx, cy),
    ];
    const dLine1a = iso(u - 0.16, v + hd, plinthH + 0.3, cx, cy);
    const dLine1b = iso(u + 0.16, v + hd, plinthH + 0.3, cx, cy);
    const dLine2a = iso(u - 0.16, v + hd, plinthH + 0.16, cx, cy);
    const dLine2b = iso(u + 0.16, v + hd, plinthH + 0.16, cx, cy);
    const beacon = iso(u - 0.32, v - 0.24, zTop + 0.92, cx, cy);
    return (
      <g data-station-variant="sawtooth-hall">
        {plinth}
        <IsoBoxZ u={u} v={v} hw={hw} hd={hd} z0={plinthH} h={wallH} topFill="var(--kb-iso-top)" leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
        {bayEls}
        {/* Corner chimney stack */}
        <IsoBoxZ u={u - 0.32} v={v - 0.24} hw={0.11} hd={0.11} z0={zTop + 0.1} h={0.82} topFill={tint} leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
        <polygon points={pts(door)} fill="var(--kb-surface-muted)" stroke="var(--kb-border)" strokeWidth="1.1" />
        <line x1={dLine1a.x} y1={dLine1a.y} x2={dLine1b.x} y2={dLine1b.y} stroke="var(--kb-border)" strokeWidth="0.9" />
        <line x1={dLine2a.x} y1={dLine2a.y} x2={dLine2b.x} y2={dLine2b.y} stroke="var(--kb-border)" strokeWidth="0.9" />
        <circle cx={beacon.x} cy={beacon.y - 4} r="3.8" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
      </g>
    );
  }

  if (variant === 1) {
    // 1: Server Plant Hall (parapet roof + twin roof cooling fan housings + louvered side vents)
    const wallH = 0.72;
    const zTop = plinthH + wallH;
    const hw = 0.5;
    const hd = 0.44;
    const fan1 = iso(u - 0.2, v, zTop + 0.08, cx, cy);
    const fan2 = iso(u + 0.2, v, zTop + 0.08, cx, cy);
    const beacon = iso(u + 0.36, v - 0.28, zTop + 0.48, cx, cy);
    const mastB = iso(u + 0.36, v - 0.28, zTop, cx, cy);
    const vents = [0.22, 0.38, 0.54].map((zOff) => {
      const a = iso(u - 0.34, v + hd, plinthH + zOff, cx, cy);
      const b = iso(u + 0.04, v + hd, plinthH + zOff, cx, cy);
      return <line key={zOff} x1={a.x} y1={a.y} x2={b.x} y2={b.y} stroke="var(--kb-border)" strokeWidth="1.1" />;
    });
    const panel = [
      iso(u + 0.14, v + hd, plinthH + 0.56, cx, cy),
      iso(u + 0.38, v + hd, plinthH + 0.56, cx, cy),
      iso(u + 0.38, v + hd, plinthH + 0.18, cx, cy),
      iso(u + 0.14, v + hd, plinthH + 0.18, cx, cy),
    ];
    return (
      <g data-station-variant="server-hall">
        {plinth}
        <IsoBoxZ u={u} v={v} hw={hw} hd={hd} z0={plinthH} h={wallH} topFill={tint} leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
        {/* Twin roof cooling fan units */}
        {[fan1, fan2].map((f, idx) => (
          <g key={idx}>
            <ellipse cx={f.x} cy={f.y + 2} rx="12" ry="6" fill="var(--kb-iso-right)" stroke="var(--kb-border)" strokeWidth="1.1" />
            <ellipse cx={f.x} cy={f.y} rx="12" ry="6" fill="var(--kb-iso-top)" stroke="var(--kb-border)" strokeWidth="1.1" />
            <ellipse cx={f.x} cy={f.y} rx="7.5" ry="3.6" fill="var(--kb-surface-muted)" stroke="var(--kb-border)" strokeWidth="0.9" />
            <line x1={f.x - 6} y1={f.y} x2={f.x + 6} y2={f.y} stroke="var(--kb-border)" strokeWidth="1" />
            <line x1={f.x} y1={f.y - 3} x2={f.x} y2={f.y + 3} stroke="var(--kb-border)" strokeWidth="1" />
          </g>
        ))}
        {vents}
        <polygon points={pts(panel)} fill="var(--kb-surface-muted)" stroke="var(--kb-border)" strokeWidth="1" />
        <line x1={mastB.x} y1={mastB.y} x2={beacon.x} y2={beacon.y} stroke="var(--kb-border)" strokeWidth="1.4" />
        <circle cx={beacon.x} cy={beacon.y} r="3.8" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
      </g>
    );
  }

  if (variant === 2) {
    // 2: Isometric Cylindrical Silo Tank (elliptical cap + curved walls + rib bands + sight glass)
    const bot = iso(u, v, plinthH + 0.04, cx, cy);
    const mid1 = iso(u, v, plinthH + 0.44, cx, cy);
    const mid2 = iso(u, v, plinthH + 0.84, cx, cy);
    const top = iso(u, v, plinthH + 1.24, cx, cy);
    const rx = 25;
    const ry = 12.5;
    return (
      <g data-station-variant="silo-tank">
        {plinth}
        {/* Cylinder body: left lit half + right shaded half */}
        <path
          d={`M ${bot.x - rx} ${bot.y} L ${top.x - rx} ${top.y} A ${rx} ${ry} 0 0 0 ${top.x + rx} ${top.y} L ${bot.x + rx} ${bot.y} A ${rx} ${ry} 0 0 1 ${bot.x - rx} ${bot.y} Z`}
          fill="var(--kb-iso-left)"
          stroke="var(--kb-border)"
          strokeWidth="1.25"
        />
        <path
          d={`M ${bot.x} ${bot.y + ry} L ${top.x} ${top.y + ry} A ${rx} ${ry} 0 0 0 ${top.x + rx} ${top.y} L ${bot.x + rx} ${bot.y} A ${rx} ${ry} 0 0 1 ${bot.x} ${bot.y + ry} Z`}
          fill="var(--kb-iso-right)"
          stroke="var(--kb-border)"
          strokeWidth="1.1"
        />
        {/* Horizontal rib rings */}
        <path d={`M ${mid1.x - rx} ${mid1.y} A ${rx} ${ry} 0 0 0 ${mid1.x + rx} ${mid1.y}`} fill="none" stroke="var(--kb-border)" strokeWidth="1" opacity="0.7" />
        <path d={`M ${mid2.x - rx} ${mid2.y} A ${rx} ${ry} 0 0 0 ${mid2.x + rx} ${mid2.y}`} fill="none" stroke="var(--kb-border)" strokeWidth="1" opacity="0.7" />
        {/* Front level sight glass */}
        <rect x={bot.x - 11} y={top.y + 12} width="5" height={bot.y - top.y - 6} rx="1" fill="var(--kb-surface-muted)" stroke="var(--kb-border)" strokeWidth="1" />
        <rect x={bot.x - 10} y={mid1.y + 2} width="3" height={bot.y - mid1.y + 4} fill={tint} />
        {/* Elliptical lit top cap + dome hatch */}
        <ellipse cx={top.x} cy={top.y} rx={rx} ry={ry} fill={tint} stroke="var(--kb-border)" strokeWidth="1.25" />
        <ellipse cx={top.x} cy={top.y} rx={rx * 0.48} ry={ry * 0.48} fill="var(--kb-iso-top)" stroke="var(--kb-border)" strokeWidth="1" />
        <circle cx={top.x} cy={top.y - 2} r="3.8" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
      </g>
    );
  }

  if (variant === 3) {
    // 3: Multi-Floor Control Tower (3 lit horizontal window bands + rooftop observation deck + mast)
    const hw = 0.36;
    const hd = 0.36;
    const hTower = 1.24;
    const zTop = plinthH + hTower;
    const mastB = iso(u, v, zTop + 0.16, cx, cy);
    const mastT = iso(u, v, zTop + 0.62, cx, cy);
    const floors = [0.24, 0.56, 0.88].map((zOff) => {
      const fl = [
        iso(u - hw + 0.05, v + hd, plinthH + zOff + 0.14, cx, cy),
        iso(u + hw - 0.05, v + hd, plinthH + zOff + 0.14, cx, cy),
        iso(u + hw - 0.05, v + hd, plinthH + zOff, cx, cy),
        iso(u - hw + 0.05, v + hd, plinthH + zOff, cx, cy),
      ];
      const fr = [
        iso(u + hw, v - hd + 0.05, plinthH + zOff + 0.14, cx, cy),
        iso(u + hw, v + hd - 0.05, plinthH + zOff + 0.14, cx, cy),
        iso(u + hw, v + hd - 0.05, plinthH + zOff, cx, cy),
        iso(u + hw, v - hd + 0.05, plinthH + zOff, cx, cy),
      ];
      return (
        <g key={zOff}>
          <polygon points={pts(fl)} fill={tint} stroke="var(--kb-border)" strokeWidth="0.9" />
          <polygon points={pts(fr)} fill={tint} opacity="0.6" stroke="var(--kb-border)" strokeWidth="0.9" />
        </g>
      );
    });
    return (
      <g data-station-variant="control-tower">
        {plinth}
        <IsoBoxZ u={u} v={v} hw={hw} hd={hd} z0={plinthH} h={hTower} topFill="var(--kb-iso-top)" leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
        {floors}
        {/* Crown deck */}
        <IsoBoxZ u={u} v={v} hw={0.42} hd={0.42} z0={zTop} h={0.16} topFill={tint} leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
        <line x1={mastB.x} y1={mastB.y} x2={mastT.x} y2={mastT.y} stroke="var(--kb-border)" strokeWidth="1.5" />
        <circle cx={mastT.x} cy={mastT.y} r="4" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
      </g>
    );
  }

  if (variant === 4) {
    // 4: Gantry Press / Inspection Arch (twin columns + overhead crossbeam + central press head)
    const colH = 0.82;
    const beamZ = plinthH + colH;
    const beacon = iso(u, v, beamZ + 0.28, cx, cy);
    return (
      <g data-station-variant="gantry-press">
        {plinth}
        {/* Work bed in center */}
        <IsoBoxZ u={u} v={v} hw={0.28} hd={0.28} z0={plinthH} h={0.18} topFill="var(--kb-surface-muted)" leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
        {/* Back pillar (u - 0.34) */}
        <IsoBoxZ u={u - 0.34} v={v} hw={0.12} hd={0.22} z0={plinthH} h={colH} topFill="var(--kb-iso-top)" leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
        {/* Press head hanging under beam */}
        <IsoBoxZ u={u} v={v} hw={0.18} hd={0.18} z0={beamZ - 0.28} h={0.28} topFill="var(--kb-iso-top)" leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
        {/* Front pillar (u + 0.34) */}
        <IsoBoxZ u={u + 0.34} v={v} hw={0.12} hd={0.22} z0={plinthH} h={colH} topFill="var(--kb-iso-top)" leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
        {/* Heavy overhead crossbeam */}
        <IsoBoxZ u={u} v={v} hw={0.5} hd={0.26} z0={beamZ} h={0.26} topFill={tint} leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
        <circle cx={beacon.x} cy={beacon.y} r="4" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
      </g>
    );
  }

  if (variant === 5) {
    // 5: Comms Bunker (stepped bunker + angled parabolic radar dish + beacon mast)
    const zMid = plinthH + 0.56;
    const dishCenter = iso(u - 0.08, v - 0.08, zMid + 0.56, cx, cy);
    const dishPedestal = iso(u - 0.08, v - 0.08, zMid + 0.12, cx, cy);
    const beacon = iso(u + 0.26, v + 0.2, zMid + 0.44, cx, cy);
    const mastB = iso(u + 0.26, v + 0.2, zMid, cx, cy);
    const screen = [
      iso(u - 0.28, v + 0.44, plinthH + 0.4, cx, cy),
      iso(u + 0.14, v + 0.44, plinthH + 0.4, cx, cy),
      iso(u + 0.14, v + 0.44, plinthH + 0.14, cx, cy),
      iso(u - 0.28, v + 0.44, plinthH + 0.14, cx, cy),
    ];
    return (
      <g data-station-variant="comms-bunker">
        {plinth}
        <IsoBoxZ u={u} v={v} hw={0.44} hd={0.44} z0={plinthH} h={0.56} topFill="var(--kb-iso-top)" leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
        <polygon points={pts(screen)} fill="var(--kb-surface-muted)" stroke="var(--kb-border)" strokeWidth="1" />
        <line x1={dishPedestal.x} y1={dishPedestal.y} x2={dishCenter.x} y2={dishCenter.y} stroke="var(--kb-border)" strokeWidth="2" />
        <ellipse
          cx={dishCenter.x}
          cy={dishCenter.y}
          rx="16"
          ry="9"
          transform={`rotate(-26 ${dishCenter.x} ${dishCenter.y})`}
          fill={tint}
          stroke="var(--kb-border)"
          strokeWidth="1.25"
        />
        <ellipse
          cx={dishCenter.x + 1}
          cy={dishCenter.y - 1}
          rx="9"
          ry="4.5"
          transform={`rotate(-26 ${dishCenter.x + 1} ${dishCenter.y - 1})`}
          fill="var(--kb-iso-top)"
          stroke="var(--kb-border)"
          strokeWidth="0.9"
        />
        <line x1={dishCenter.x} y1={dishCenter.y} x2={dishCenter.x + 7} y2={dishCenter.y - 9} stroke="var(--kb-border)" strokeWidth="1.2" />
        <circle cx={dishCenter.x + 7} cy={dishCenter.y - 9} r="2" fill="var(--kb-ink)" />
        <line x1={mastB.x} y1={mastB.y} x2={beacon.x} y2={beacon.y} stroke="var(--kb-border)" strokeWidth="1.4" />
        <circle cx={beacon.x} cy={beacon.y} r="3.8" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
      </g>
    );
  }

  if (variant === 6) {
    // 6: Geodesic Radome Observatory (stepped base collar + faceted dome hemisphere)
    const collarH = 0.34;
    const domeBase = iso(u, v, plinthH + collarH + 0.04, cx, cy);
    const r = 24;
    return (
      <g data-station-variant="radar-dome">
        {plinth}
        <IsoBoxZ u={u} v={v} hw={0.46} hd={0.46} z0={plinthH} h={collarH} topFill="var(--kb-iso-top)" leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
        {/* Dome silhouette */}
        <path
          d={`M ${domeBase.x - r} ${domeBase.y} A ${r} ${r} 0 0 1 ${domeBase.x + r} ${domeBase.y} A ${r} ${r * 0.45} 0 0 1 ${domeBase.x - r} ${domeBase.y} Z`}
          fill={tint}
          stroke="var(--kb-border)"
          strokeWidth="1.25"
        />
        {/* Shaded right crescent */}
        <path
          d={`M ${domeBase.x + 3} ${domeBase.y - r + 1} A ${r} ${r} 0 0 1 ${domeBase.x + r} ${domeBase.y} A ${r} ${r * 0.45} 0 0 1 ${domeBase.x} ${domeBase.y + r * 0.45} Q ${domeBase.x + 10} ${domeBase.y - 6} ${domeBase.x + 3} ${domeBase.y - r + 1} Z`}
          fill="var(--kb-iso-right)"
          opacity="0.45"
        />
        {/* Geodesic latitude & meridian ribs */}
        <path d={`M ${domeBase.x - r * 0.86} ${domeBase.y - 10} Q ${domeBase.x} ${domeBase.y - 2} ${domeBase.x + r * 0.86} ${domeBase.y - 10}`} fill="none" stroke="var(--kb-border)" strokeWidth="0.9" opacity="0.7" />
        <path d={`M ${domeBase.x} ${domeBase.y - r} Q ${domeBase.x - 10} ${domeBase.y - 8} ${domeBase.x - 8} ${domeBase.y + 8}`} fill="none" stroke="var(--kb-border)" strokeWidth="0.9" opacity="0.7" />
        <path d={`M ${domeBase.x} ${domeBase.y - r} Q ${domeBase.x + 10} ${domeBase.y - 8} ${domeBase.x + 8} ${domeBase.y + 8}`} fill="none" stroke="var(--kb-border)" strokeWidth="0.9" opacity="0.7" />
        <circle cx={domeBase.x} cy={domeBase.y - r} r="4" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
      </g>
    );
  }

  // 7: Power Substation (transformer chassis + vertical cooling fins + twin HV insulators)
  const bodyH = 0.68;
  const zTop = plinthH + bodyH;
  const ins1b = iso(u - 0.16, v - 0.12, zTop, cx, cy);
  const ins1t = iso(u - 0.16, v - 0.12, zTop + 0.48, cx, cy);
  const ins2b = iso(u + 0.16, v - 0.12, zTop, cx, cy);
  const ins2t = iso(u + 0.16, v - 0.12, zTop + 0.48, cx, cy);
  const beacon = iso(u, v + 0.16, zTop + 0.08, cx, cy);
  const fins = [-0.24, -0.08, 0.08, 0.24].map((uOff) => {
    const a = iso(u + uOff, v + 0.4, plinthH + 0.56, cx, cy);
    const b = iso(u + uOff, v + 0.4, plinthH + 0.12, cx, cy);
    return <line key={uOff} x1={a.x} y1={a.y} x2={b.x} y2={b.y} stroke="var(--kb-border)" strokeWidth="1.2" />;
  });
  return (
    <g data-station-variant="substation">
      {plinth}
      <IsoBoxZ u={u} v={v} hw={0.44} hd={0.4} z0={plinthH} h={bodyH} topFill={tint} leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
      {fins}
      {/* Twin ceramic HV insulator stacks */}
      {[
        [ins1b, ins1t],
        [ins2b, ins2t],
      ].map(([b, t], idx) => (
        <g key={idx}>
          <line x1={b.x} y1={b.y} x2={t.x} y2={t.y} stroke="var(--kb-border)" strokeWidth="2.2" />
          <line x1={t.x - 4} y1={t.y + 4} x2={t.x + 4} y2={t.y + 4} stroke="var(--kb-border)" strokeWidth="1.2" />
          <line x1={t.x - 4} y1={t.y + 8} x2={t.x + 4} y2={t.y + 8} stroke="var(--kb-border)" strokeWidth="1.2" />
          <circle cx={t.x} cy={t.y} r="2.2" fill="var(--kb-iso-top)" stroke="var(--kb-border)" strokeWidth="1" />
        </g>
      ))}
      <line x1={ins1t.x} y1={ins1t.y} x2={ins2t.x} y2={ins2t.y} stroke="var(--kb-border)" strokeWidth="1" strokeDasharray="2 2" />
      <circle cx={beacon.x} cy={beacon.y} r="3.8" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
    </g>
  );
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

function DualLaneLink({
  points,
  color,
  badge,
  badgePos,
}: {
  points: Pt[];
  color: string;
  badge: string;
  badgePos: Pt;
}) {
  if (points.length < 2) return null;

  const txPaths: string[] = [];
  const rxPaths: string[] = [];

  for (let i = 0; i < points.length - 1; i++) {
    const [a1, b1] = offsetSegment(points[i], points[i + 1], -3.2);
    const [a2, b2] = offsetSegment(points[i], points[i + 1], 3.2);
    txPaths.push(`M ${a1.x.toFixed(1)} ${a1.y.toFixed(1)} L ${b1.x.toFixed(1)} ${b1.y.toFixed(1)}`);
    rxPaths.push(`M ${a2.x.toFixed(1)} ${a2.y.toFixed(1)} L ${b2.x.toFixed(1)} ${b2.y.toFixed(1)}`);
  }

  const badgeW = Math.max(76, badge.length * 6.8 + 16);

  return (
    <g>
      <path
        d={txPaths.join(" ")}
        fill="none"
        stroke={color}
        strokeWidth="2.4"
        strokeLinecap="square"
        className="link-flow-tx"
      />
      <path
        d={rxPaths.join(" ")}
        fill="none"
        stroke={color}
        strokeWidth="2.4"
        strokeLinecap="square"
        opacity="0.72"
        className="link-flow-rx"
      />
      <g transform={`translate(${badgePos.x.toFixed(1)}, ${badgePos.y.toFixed(1)})`}>
        <rect
          x={-badgeW / 2}
          y={-11}
          width={badgeW}
          height={22}
          fill="var(--kb-surface)"
          stroke={color}
          strokeWidth="1.5"
        />
        <text
          x="0"
          y="3.5"
          textAnchor="middle"
          fill={color}
          fontFamily="var(--font-mono)"
          fontSize="10"
          fontWeight="600"
          letterSpacing="0.04em"
        >
          {badge}
        </text>
      </g>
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

  // 1. Selected exit node gets the right-hand diamond vertex (4.5, 0.5).
  // 2. Active dial targets get the direct -u arm (-2.2, 4.5) next to local (0.5, 4.5)
  //    so direct SSH dial links run along an exact 2:1 axis with zero collisions.
  // 3. Remaining peers fill symmetric outer arms around the central diamond so the
  //    center (Direct QUIC) and bottom vertex (4.5, 4.5 AMP elbow) stay completely clear.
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

  const curatedSlots = [
    { u: 4.5, v: 0.5 }, // Right diamond vertex (exit node)
    { u: -2.2, v: 4.5 }, // Top-left arm (-u from local; ideal for active dial)
    { u: 0.5, v: 7.0 }, // Bottom-left arm (+v from local)
    { u: 4.5, v: -2.2 }, // Top-right arm (-v from exit)
    { u: 7.0, v: 0.5 }, // Bottom-right arm (+u from exit)
    { u: -2.2, v: 7.0 }, // Far bottom-left
    { u: 7.0, v: -2.2 }, // Far top-right
  ];

  ordered.forEach((node, idx) => {
    if (idx < curatedSlots.length) {
      pos.set(node.name.toLowerCase(), curatedSlots[idx]);
    } else {
      const extra = idx - curatedSlots.length;
      const side = extra % 2 === 0 ? 1 : -1;
      const step = Math.floor(extra / 2) + 1;
      pos.set(node.name.toLowerCase(), {
        u: side > 0 ? 7.0 + step * 1.8 : -2.2 - step * 1.8,
        v: side > 0 ? 0.5 + step * 1.8 : 4.5 + step * 1.8,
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
  selectedNode,
  onSelectNode,
}: IsoTopologyMapProps) {
  const remotes = nodes.filter((n) => !n.isLocal);
  const activeDialTargets = new Set(sessions.map((s) => s.target.toLowerCase()));
  const remotePos = assignRemotePositions(remotes, activeDialTargets);
  const stationStyles = assignStationStyles(nodes);

  const relayCoord = { u: 0.5, v: 0.5 };
  const localCoord = { u: 0.5, v: 4.5 };

  // Compute viewBox bounds dynamically across all stations and lattice
  const cx = 440;
  const cy = 76;
  const allCoords = [
    relayCoord,
    localCoord,
    { u: 4.5, v: 4.5 }, // AMP elbow reserve
    ...Array.from(remotePos.values()),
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
  const vbMinX = Math.floor(minX);
  const vbMinY = Math.floor(Math.min(0, minY));
  const vbWidth = Math.ceil(maxX - vbMinX);
  const vbHeight = Math.ceil(maxY - vbMinY);

  const relayBase = iso(relayCoord.u, relayCoord.v, 0, cx, cy);
  const relayTop = iso(relayCoord.u, relayCoord.v, 1.55, cx, cy);
  const localAnchor = iso(localCoord.u, localCoord.v, 0.25, cx, cy);
  const relayUsedByDial = sessions.some(
    (s) => s.route === "relay" || !s.route,
  );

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

  return (
    <div className="topo-stage tx-dots">
      <svg
        className="topo-svg"
        viewBox={`${vbMinX} ${vbMinY} ${vbWidth} ${vbHeight}`}
        role="img"
        aria-label="Isometric room topology map"
      >
        {/* 2:1 Isometric Lattice Floor */}
        <g stroke="var(--kb-iso-grid)" strokeWidth="1" opacity="0.65">
          {Array.from({ length: 8 }).map((_, i) => {
            const u = -1 + i;
            const p0 = iso(u, -1, 0, cx, cy);
            const p1 = iso(u, 6, 0, cx, cy);
            return (
              <line
                key={`u-${u}`}
                x1={p0.x}
                y1={p0.y}
                x2={p1.x}
                y2={p1.y}
              />
            );
          })}
          {Array.from({ length: 8 }).map((_, i) => {
            const v = -1 + i;
            const p0 = iso(-1, v, 0, cx, cy);
            const p1 = iso(6, v, 0, cx, cy);
            return (
              <line
                key={`v-${v}`}
                x1={p0.x}
                y1={p0.y}
                x2={p1.x}
                y2={p1.y}
              />
            );
          })}
        </g>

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
            fill={relayUsedByDial ? "var(--kb-info)" : "var(--kb-ink-muted)"}
            fontFamily="var(--font-mono)"
            fontSize="9"
          >
            {relayUsedByDial ? "ssh relay active" : relayHost}
          </text>
        </g>

        {/* Active Exit Link (Signal Orange, dual-lane TX/RX) */}
        {exitTargetCoord && (exitIsDirect || exitIsAmp || exitData?.enabled) && (() => {
          const targetPt = iso(exitTargetCoord.u, exitTargetCoord.v, 0.35, cx, cy);
          if (exitIsAmp) {
            // Flat 90° isometric L-bend with corner tile (NOT a 3D node!)
            const cornerU = exitTargetCoord.u;
            const cornerV = localCoord.v;
            const cornerPt = iso(cornerU, cornerV, 0.15, cx, cy);
            const tile = [
              iso(cornerU - 0.32, cornerV - 0.32, 0.04, cx, cy),
              iso(cornerU + 0.32, cornerV - 0.32, 0.04, cx, cy),
              iso(cornerU + 0.32, cornerV + 0.32, 0.04, cx, cy),
              iso(cornerU - 0.32, cornerV + 0.32, 0.04, cx, cy),
            ];
            return (
              <g data-testid="topo-exit-link" data-route="amp">
                <polygon
                  points={pts(tile)}
                  fill="var(--kb-signal-soft)"
                  stroke="var(--kb-signal)"
                  strokeWidth="1.5"
                />
                <DualLaneLink
                  points={[localAnchor, cornerPt, targetPt]}
                  color="var(--kb-signal)"
                  badge="VIA AMP · UDP"
                  badgePos={{ x: cornerPt.x, y: cornerPt.y + 22 }}
                />
              </g>
            );
          }

          const mid = {
            x: (localAnchor.x + targetPt.x) / 2,
            y: (localAnchor.y + targetPt.y) / 2 - 14,
          };
          const badge = exitIsDirect
            ? "DIRECT QUIC"
            : (exitData?.status || "EXIT").toUpperCase();
          return (
            <g data-testid="topo-exit-link" data-route="direct">
              <DualLaneLink
                points={[localAnchor, targetPt]}
                color="var(--kb-signal)"
                badge={badge}
                badgePos={mid}
              />
            </g>
          );
        })()}

        {/* Active `tunn dial` Sessions (Info Blue, dual-lane TX/RX) */}
        {Array.from(sessionsByTarget.values()).map((sess, idx) => {
          const targetKey = sess.target.toLowerCase();
          const coord = remotePos.get(targetKey);
          if (!coord) return null;
          const targetPt = iso(coord.u, coord.v, 0.35, cx, cy);
          const badge = formatRouteBadge(sess.route, sess.amp);

          if (sess.route === "relay" || !sess.route) {
            const mid = {
              x: (relayTop.x + targetPt.x) / 2,
              y: (relayTop.y + targetPt.y) / 2 - 10 + idx * 14,
            };
            return (
              <g
                key={`dial-${sess.pid}-${sess.target}`}
                data-testid={`topo-dial-link-${sess.target}`}
              >
                <DualLaneLink
                  points={[localAnchor, relayTop, targetPt]}
                  color="var(--kb-info)"
                  badge={badge}
                  badgePos={mid}
                />
              </g>
            );
          }

          if (sess.route === "peer-relay") {
            let cornerU = localCoord.u;
            let cornerV = coord.v;
            if (
              Math.abs(coord.u - localCoord.u) < 0.01 ||
              Math.abs(coord.v - localCoord.v) < 0.01
            ) {
              // Avoid collapsing the elbow onto either endpoint when aligned on u or v.
              const midU = (localCoord.u + coord.u) / 2;
              const midV = (localCoord.v + coord.v) / 2;
              if (Math.abs(coord.v - localCoord.v) < 0.01) {
                cornerU = midU;
                cornerV = midV - 1.25;
              } else {
                cornerU = midU - 1.25;
                cornerV = midV;
              }
            }
            const cornerPt = iso(cornerU, cornerV, 0.15, cx, cy);
            const tile = [
              iso(cornerU - 0.28, cornerV - 0.28, 0.04, cx, cy),
              iso(cornerU + 0.28, cornerV - 0.28, 0.04, cx, cy),
              iso(cornerU + 0.28, cornerV + 0.28, 0.04, cx, cy),
              iso(cornerU - 0.28, cornerV + 0.28, 0.04, cx, cy),
            ];
            return (
              <g
                key={`dial-${sess.pid}-${sess.target}`}
                data-testid={`topo-dial-link-${sess.target}`}
              >
                <polygon
                  points={pts(tile)}
                  fill="var(--kb-info-soft)"
                  stroke="var(--kb-info)"
                  strokeWidth="1.5"
                />
                <DualLaneLink
                  points={[localAnchor, cornerPt, targetPt]}
                  color="var(--kb-info)"
                  badge={badge}
                  badgePos={{ x: cornerPt.x, y: cornerPt.y - 20 }}
                />
              </g>
            );
          }

          const mid = {
            x: (localAnchor.x + targetPt.x) / 2 + 44,
            y: (localAnchor.y + targetPt.y) / 2 - 38 + idx * 14,
          };
          return (
            <g
              key={`dial-${sess.pid}-${sess.target}`}
              data-testid={`topo-dial-link-${sess.target}`}
            >
              <DualLaneLink
                points={[localAnchor, targetPt]}
                color="var(--kb-info)"
                badge={badge}
                badgePos={mid}
              />
            </g>
          );
        })}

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
              <IsoStation
                variant={stationStyles.get(localName.toLowerCase())?.variant ?? 0}
                tint={stationStyles.get(localName.toLowerCase())?.tint ?? NODE_TINTS[0]}
                u={localCoord.u}
                v={localCoord.v}
                isSelected={isSelected}
                dotColor="var(--kb-ok)"
                cx={cx}
                cy={cy}
              />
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

          const metaParts: string[] = [];
          if (node.platform) metaParts.push(node.platform);
          if (node.nat) metaParts.push(node.nat);
          if (isSleeping) metaParts.push("sleeping");
          else if (!isOnline) metaParts.push(node.status || "offline");
          const metaLine = metaParts.join(" · ") || (node.relay ? "relay" : "node");
          const plateW = Math.max(112, Math.max(node.name.length * 7.2, metaLine.length * 5.8) + 20);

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
              <IsoStation
                variant={stationStyles.get(node.name.toLowerCase())?.variant ?? 0}
                tint={stationStyles.get(node.name.toLowerCase())?.tint ?? NODE_TINTS[0]}
                u={coord.u}
                v={coord.v}
                isSelected={isSelected}
                isExit={node.isSelectedExit}
                isSleeping={isSleeping}
                dotColor={dotColor}
                cx={cx}
                cy={cy}
              />
              <rect
                x={base.x - plateW / 2}
                y={base.y + 22}
                width={plateW}
                height="30"
                rx="2"
                fill="var(--kb-surface)"
                stroke={isSelected || node.isSelectedExit ? "var(--kb-signal)" : "var(--kb-border)"}
                strokeWidth="1"
              />
              <text
                x={base.x}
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
                x={base.x}
                y={base.y + 47}
                textAnchor="middle"
                fill={node.isSelectedExit ? "var(--kb-signal)" : "var(--kb-ink-muted)"}
                fontFamily="var(--font-mono)"
                fontSize="9"
              >
                {metaLine}
              </text>
            </g>
          );
        })}
      </svg>
    </div>
  );
}
