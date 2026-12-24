import type { ReactNode } from "react";

export interface IsoPt {
  x: number;
  y: number;
}

export const ISO_TILE_W = 54;
export const ISO_TILE_H = 27; // Exact 2:1 isometric projection
export const ISO_ELEV = 22;

export function isoProject(
  u: number,
  v: number,
  z = 0,
  cx = 440,
  cy = 76,
): IsoPt {
  return {
    x: cx + (u - v) * ISO_TILE_W,
    y: cy + (u + v) * ISO_TILE_H - z * ISO_ELEV,
  };
}

export function isoPts(points: IsoPt[]): string {
  return points.map((p) => `${p.x.toFixed(1)},${p.y.toFixed(1)}`).join(" ");
}

export const NODE_TINTS = [
  "var(--kb-node-tint-0)",
  "var(--kb-node-tint-1)",
  "var(--kb-node-tint-2)",
  "var(--kb-node-tint-3)",
  "var(--kb-node-tint-4)",
  "var(--kb-node-tint-5)",
] as const;

export const BUILDING_VARIANT_COUNT = 20;

export interface StationStyle {
  variant: number;
  tint: string;
}

export function hashNodeName(name: string): number {
  let h = 2166136261;
  const s = name.toLowerCase();
  for (let i = 0; i < s.length; i++) {
    h ^= s.charCodeAt(i);
    h = Math.imul(h, 16777619);
  }
  return h >>> 0;
}

/**
 * Deterministically assigns each node a unique building silhouette (up to 20)
 * and soft identity tint (up to 6) within the current room, using FNV-1a hash
 * + linear probing so rooms up to 20 nodes never repeat a building.
 */
export function assignStationStyles<
  T extends { name: string; isLocal?: boolean; status: string },
>(nodes: T[]): Map<string, StationStyle> {
  const result = new Map<string, StationStyle>();
  const usedVariants = new Set<number>();
  const usedTints = new Set<number>();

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
    let variant = h % BUILDING_VARIANT_COUNT;
    if (usedVariants.size < BUILDING_VARIANT_COUNT) {
      while (usedVariants.has(variant)) {
        variant = (variant + 1) % BUILDING_VARIANT_COUNT;
      }
    }
    usedVariants.add(variant);

    let tintIdx = (h >>> 5) % NODE_TINTS.length;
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

export function IsoBoxZ({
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
  strokeWidth = 1.25,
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
  const t0 = isoProject(u - hw, v - hd, z1, cx, cy);
  const t1 = isoProject(u + hw, v - hd, z1, cx, cy);
  const t2 = isoProject(u + hw, v + hd, z1, cx, cy);
  const t3 = isoProject(u - hw, v + hd, z1, cx, cy);

  const b1 = isoProject(u + hw, v - hd, z0, cx, cy);
  const b2 = isoProject(u + hw, v + hd, z0, cx, cy);
  const b3 = isoProject(u - hw, v + hd, z0, cx, cy);

  return (
    <g>
      <polygon
        points={isoPts([t3, t2, b2, b3])}
        fill={leftFill}
        stroke={stroke}
        strokeWidth={strokeWidth}
        strokeLinejoin="round"
      />
      <polygon
        points={isoPts([t2, t1, b1, b2])}
        fill={rightFill}
        stroke={stroke}
        strokeWidth={strokeWidth}
        strokeLinejoin="round"
      />
      <polygon
        points={isoPts([t0, t1, t2, t3])}
        fill={topFill}
        stroke={stroke}
        strokeWidth={strokeWidth}
        strokeLinejoin="round"
      />
    </g>
  );
}

/**
 * Renders one of 20 distinct Kitbash architectural isometric buildings:
 *  0: sawtooth-hall     1: server-hall       2: silo-tank         3: control-tower
 *  4: gantry-press      5: comms-bunker      6: radar-dome        7: substation
 *  8: twin-silos        9: cooling-tower    10: water-tower      11: hangar-arch
 * 12: solar-array      13: greenhouse-bay   14: crane-yard       15: data-vault
 * 16: beacon-tower     17: container-stack  18: helipad-deck     19: pump-manifold
 */
export function IsoStation({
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
  const p = (du: number, dv: number, dz: number) =>
    isoProject(u + du, v + dv, dz, cx, cy);

  const ringRing = [
    p(-0.86, -0.86, 0),
    p(0.86, -0.86, 0),
    p(0.86, 0.86, 0),
    p(-0.86, 0.86, 0),
  ];

  if (isSleeping) {
    const pad = [
      p(-0.58, -0.58, 0),
      p(0.58, -0.58, 0),
      p(0.58, 0.58, 0),
      p(-0.58, 0.58, 0),
    ];
    return (
      <g data-station-variant="sleeping">
        {isSelected && (
          <polygon
            points={isoPts(ringRing)}
            fill="none"
            stroke="var(--kb-signal)"
            strokeWidth="1.8"
            strokeDasharray="4 3"
          />
        )}
        <polygon
          points={isoPts(pad)}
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
  const plinth: ReactNode = (
    <>
      {isSelected && (
        <polygon
          points={isoPts(ringRing)}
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

  const vIdx = ((variant % BUILDING_VARIANT_COUNT) + BUILDING_VARIANT_COUNT) % BUILDING_VARIANT_COUNT;

  switch (vIdx) {
    case 0: {
      // 0: Sawtooth Factory Hall
      const wallH = 0.68;
      const zTop = plinthH + wallH;
      const rise = 0.34;
      const hw = 0.5;
      const hd = 0.44;
      const bays = [0, 1].map((i) => {
        const u0 = -hw + i * hw;
        const u1 = u0 + hw;
        return (
          <g key={i}>
            <polygon points={isoPts([p(u0, -hd, zTop), p(u1, -hd, zTop + rise), p(u1, hd, zTop + rise), p(u0, hd, zTop)])} fill="var(--kb-iso-top)" stroke="var(--kb-border)" strokeWidth="1.2" strokeLinejoin="round" />
            <polygon points={isoPts([p(u1, -hd, zTop + rise), p(u1, hd, zTop + rise), p(u1, hd, zTop), p(u1, -hd, zTop)])} fill={tint} stroke="var(--kb-border)" strokeWidth="1.2" strokeLinejoin="round" />
            <polygon points={isoPts([p(u0, hd, zTop), p(u1, hd, zTop + rise), p(u1, hd, zTop)])} fill="var(--kb-iso-left)" stroke="var(--kb-border)" strokeWidth="1.2" strokeLinejoin="round" />
          </g>
        );
      });
      const door = [p(-0.16, hd, plinthH + 0.44), p(0.16, hd, plinthH + 0.44), p(0.16, hd, plinthH), p(-0.16, hd, plinthH)];
      const beacon = p(-0.32, -0.24, zTop + 0.92);
      return (
        <g data-station-variant="sawtooth-hall">
          {plinth}
          <IsoBoxZ u={u} v={v} hw={hw} hd={hd} z0={plinthH} h={wallH} topFill="var(--kb-iso-top)" leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          {bays}
          <IsoBoxZ u={u - 0.32} v={v - 0.24} hw={0.11} hd={0.11} z0={zTop + 0.1} h={0.82} topFill={tint} leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          <polygon points={isoPts(door)} fill="var(--kb-surface-muted)" stroke="var(--kb-border)" strokeWidth="1.1" />
          <circle cx={beacon.x} cy={beacon.y - 4} r="3.8" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
        </g>
      );
    }

    case 1: {
      // 1: Server Plant Hall (twin circular roof cooling fans)
      const wallH = 0.72;
      const zTop = plinthH + wallH;
      const fans = [p(-0.2, 0, zTop + 0.08), p(0.2, 0, zTop + 0.08)];
      const mastB = p(0.36, -0.28, zTop);
      const beacon = p(0.36, -0.28, zTop + 0.48);
      return (
        <g data-station-variant="server-hall">
          {plinth}
          <IsoBoxZ u={u} v={v} hw={0.5} hd={0.44} z0={plinthH} h={wallH} topFill={tint} leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          {fans.map((f, idx) => (
            <g key={idx}>
              <ellipse cx={f.x} cy={f.y + 2} rx="12" ry="6" fill="var(--kb-iso-right)" stroke="var(--kb-border)" strokeWidth="1.1" />
              <ellipse cx={f.x} cy={f.y} rx="12" ry="6" fill="var(--kb-iso-top)" stroke="var(--kb-border)" strokeWidth="1.1" />
              <ellipse cx={f.x} cy={f.y} rx="7.5" ry="3.6" fill="var(--kb-surface-muted)" stroke="var(--kb-border)" strokeWidth="0.9" />
              <line x1={f.x - 6} y1={f.y} x2={f.x + 6} y2={f.y} stroke="var(--kb-border)" strokeWidth="1" />
              <line x1={f.x} y1={f.y - 3} x2={f.x} y2={f.y + 3} stroke="var(--kb-border)" strokeWidth="1" />
            </g>
          ))}
          {[0.22, 0.38, 0.54].map((zOff) => {
            const a = p(-0.34, 0.44, plinthH + zOff);
            const b = p(0.06, 0.44, plinthH + zOff);
            return <line key={zOff} x1={a.x} y1={a.y} x2={b.x} y2={b.y} stroke="var(--kb-border)" strokeWidth="1.1" />;
          })}
          <line x1={mastB.x} y1={mastB.y} x2={beacon.x} y2={beacon.y} stroke="var(--kb-border)" strokeWidth="1.4" />
          <circle cx={beacon.x} cy={beacon.y} r="3.8" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
        </g>
      );
    }

    case 2: {
      // 2: Cylindrical Silo Tank
      const bot = p(0, 0, plinthH + 0.04);
      const mid1 = p(0, 0, plinthH + 0.44);
      const mid2 = p(0, 0, plinthH + 0.84);
      const top = p(0, 0, plinthH + 1.24);
      const rx = 25;
      const ry = 12.5;
      return (
        <g data-station-variant="silo-tank">
          {plinth}
          <path d={`M ${bot.x - rx} ${bot.y} L ${top.x - rx} ${top.y} A ${rx} ${ry} 0 0 0 ${top.x + rx} ${top.y} L ${bot.x + rx} ${bot.y} A ${rx} ${ry} 0 0 1 ${bot.x - rx} ${bot.y} Z`} fill="var(--kb-iso-left)" stroke="var(--kb-border)" strokeWidth="1.25" />
          <path d={`M ${bot.x} ${bot.y + ry} L ${top.x} ${top.y + ry} A ${rx} ${ry} 0 0 0 ${top.x + rx} ${top.y} L ${bot.x + rx} ${bot.y} A ${rx} ${ry} 0 0 1 ${bot.x} ${bot.y + ry} Z`} fill="var(--kb-iso-right)" stroke="var(--kb-border)" strokeWidth="1.1" />
          <path d={`M ${mid1.x - rx} ${mid1.y} A ${rx} ${ry} 0 0 0 ${mid1.x + rx} ${mid1.y}`} fill="none" stroke="var(--kb-border)" strokeWidth="1" opacity="0.7" />
          <path d={`M ${mid2.x - rx} ${mid2.y} A ${rx} ${ry} 0 0 0 ${mid2.x + rx} ${mid2.y}`} fill="none" stroke="var(--kb-border)" strokeWidth="1" opacity="0.7" />
          <rect x={bot.x - 11} y={top.y + 12} width="5" height={bot.y - top.y - 6} rx="1" fill="var(--kb-surface-muted)" stroke="var(--kb-border)" strokeWidth="1" />
          <rect x={bot.x - 10} y={mid1.y + 2} width="3" height={bot.y - mid1.y + 4} fill={tint} />
          <ellipse cx={top.x} cy={top.y} rx={rx} ry={ry} fill={tint} stroke="var(--kb-border)" strokeWidth="1.25" />
          <ellipse cx={top.x} cy={top.y} rx={rx * 0.48} ry={ry * 0.48} fill="var(--kb-iso-top)" stroke="var(--kb-border)" strokeWidth="1" />
          <circle cx={top.x} cy={top.y - 2} r="3.8" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
        </g>
      );
    }

    case 3: {
      // 3: Multi-Floor Control Tower
      const hw = 0.36;
      const hd = 0.36;
      const hTower = 1.24;
      const zTop = plinthH + hTower;
      const mastB = p(0, 0, zTop + 0.16);
      const mastT = p(0, 0, zTop + 0.62);
      return (
        <g data-station-variant="control-tower">
          {plinth}
          <IsoBoxZ u={u} v={v} hw={hw} hd={hd} z0={plinthH} h={hTower} topFill="var(--kb-iso-top)" leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          {[0.24, 0.56, 0.88].map((zOff) => (
            <g key={zOff}>
              <polygon points={isoPts([p(-hw + 0.05, hd, plinthH + zOff + 0.14), p(hw - 0.05, hd, plinthH + zOff + 0.14), p(hw - 0.05, hd, plinthH + zOff), p(-hw + 0.05, hd, plinthH + zOff)])} fill={tint} stroke="var(--kb-border)" strokeWidth="0.9" />
              <polygon points={isoPts([p(hw, -hd + 0.05, plinthH + zOff + 0.14), p(hw, hd - 0.05, plinthH + zOff + 0.14), p(hw, hd - 0.05, plinthH + zOff), p(hw, -hd + 0.05, plinthH + zOff)])} fill={tint} opacity="0.6" stroke="var(--kb-border)" strokeWidth="0.9" />
            </g>
          ))}
          <IsoBoxZ u={u} v={v} hw={0.42} hd={0.42} z0={zTop} h={0.16} topFill={tint} leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          <line x1={mastB.x} y1={mastB.y} x2={mastT.x} y2={mastT.y} stroke="var(--kb-border)" strokeWidth="1.5" />
          <circle cx={mastT.x} cy={mastT.y} r="4" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
        </g>
      );
    }

    case 4: {
      // 4: Gantry Press / Portal Arch
      const colH = 0.82;
      const beamZ = plinthH + colH;
      const beacon = p(0, 0, beamZ + 0.28);
      return (
        <g data-station-variant="gantry-press">
          {plinth}
          <IsoBoxZ u={u} v={v} hw={0.28} hd={0.28} z0={plinthH} h={0.18} topFill="var(--kb-surface-muted)" leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          <IsoBoxZ u={u - 0.34} v={v} hw={0.12} hd={0.22} z0={plinthH} h={colH} topFill="var(--kb-iso-top)" leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          <IsoBoxZ u={u} v={v} hw={0.18} hd={0.18} z0={beamZ - 0.28} h={0.28} topFill="var(--kb-iso-top)" leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          <IsoBoxZ u={u + 0.34} v={v} hw={0.12} hd={0.22} z0={plinthH} h={colH} topFill="var(--kb-iso-top)" leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          <IsoBoxZ u={u} v={v} hw={0.5} hd={0.26} z0={beamZ} h={0.26} topFill={tint} leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          <circle cx={beacon.x} cy={beacon.y} r="4" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
        </g>
      );
    }

    case 5: {
      // 5: Comms Bunker with Parabolic Dish
      const zMid = plinthH + 0.56;
      const dishC = p(-0.08, -0.08, zMid + 0.56);
      const dishP = p(-0.08, -0.08, zMid + 0.12);
      const mastB = p(0.26, 0.2, zMid);
      const beacon = p(0.26, 0.2, zMid + 0.44);
      const screen = [p(-0.28, 0.44, plinthH + 0.4), p(0.14, 0.44, plinthH + 0.4), p(0.14, 0.44, plinthH + 0.14), p(-0.28, 0.44, plinthH + 0.14)];
      return (
        <g data-station-variant="comms-bunker">
          {plinth}
          <IsoBoxZ u={u} v={v} hw={0.44} hd={0.44} z0={plinthH} h={0.56} topFill="var(--kb-iso-top)" leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          <polygon points={isoPts(screen)} fill="var(--kb-surface-muted)" stroke="var(--kb-border)" strokeWidth="1" />
          <line x1={dishP.x} y1={dishP.y} x2={dishC.x} y2={dishC.y} stroke="var(--kb-border)" strokeWidth="2" />
          <ellipse cx={dishC.x} cy={dishC.y} rx="16" ry="9" transform={`rotate(-26 ${dishC.x} ${dishC.y})`} fill={tint} stroke="var(--kb-border)" strokeWidth="1.25" />
          <ellipse cx={dishC.x + 1} cy={dishC.y - 1} rx="9" ry="4.5" transform={`rotate(-26 ${dishC.x + 1} ${dishC.y - 1})`} fill="var(--kb-iso-top)" stroke="var(--kb-border)" strokeWidth="0.9" />
          <line x1={dishC.x} y1={dishC.y} x2={dishC.x + 7} y2={dishC.y - 9} stroke="var(--kb-border)" strokeWidth="1.2" />
          <circle cx={dishC.x + 7} cy={dishC.y - 9} r="2" fill="var(--kb-ink)" />
          <line x1={mastB.x} y1={mastB.y} x2={beacon.x} y2={beacon.y} stroke="var(--kb-border)" strokeWidth="1.4" />
          <circle cx={beacon.x} cy={beacon.y} r="3.8" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
        </g>
      );
    }

    case 6: {
      // 6: Geodesic Radome Observatory
      const collarH = 0.34;
      const domeBase = p(0, 0, plinthH + collarH + 0.04);
      const r = 24;
      return (
        <g data-station-variant="radar-dome">
          {plinth}
          <IsoBoxZ u={u} v={v} hw={0.46} hd={0.46} z0={plinthH} h={collarH} topFill="var(--kb-iso-top)" leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          <path d={`M ${domeBase.x - r} ${domeBase.y} A ${r} ${r} 0 0 1 ${domeBase.x + r} ${domeBase.y} A ${r} ${r * 0.45} 0 0 1 ${domeBase.x - r} ${domeBase.y} Z`} fill={tint} stroke="var(--kb-border)" strokeWidth="1.25" />
          <path d={`M ${domeBase.x + 3} ${domeBase.y - r + 1} A ${r} ${r} 0 0 1 ${domeBase.x + r} ${domeBase.y} A ${r} ${r * 0.45} 0 0 1 ${domeBase.x} ${domeBase.y + r * 0.45} Q ${domeBase.x + 10} ${domeBase.y - 6} ${domeBase.x + 3} ${domeBase.y - r + 1} Z`} fill="var(--kb-iso-right)" opacity="0.45" />
          <path d={`M ${domeBase.x - r * 0.86} ${domeBase.y - 10} Q ${domeBase.x} ${domeBase.y - 2} ${domeBase.x + r * 0.86} ${domeBase.y - 10}`} fill="none" stroke="var(--kb-border)" strokeWidth="0.9" opacity="0.7" />
          <path d={`M ${domeBase.x} ${domeBase.y - r} Q ${domeBase.x - 10} ${domeBase.y - 8} ${domeBase.x - 8} ${domeBase.y + 8}`} fill="none" stroke="var(--kb-border)" strokeWidth="0.9" opacity="0.7" />
          <path d={`M ${domeBase.x} ${domeBase.y - r} Q ${domeBase.x + 10} ${domeBase.y - 8} ${domeBase.x + 8} ${domeBase.y + 8}`} fill="none" stroke="var(--kb-border)" strokeWidth="0.9" opacity="0.7" />
          <circle cx={domeBase.x} cy={domeBase.y - r} r="4" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
        </g>
      );
    }

    case 7: {
      // 7: Power Substation (transformer + vertical fins + twin HV insulators)
      const bodyH = 0.68;
      const zTop = plinthH + bodyH;
      const ins1b = p(-0.16, -0.12, zTop);
      const ins1t = p(-0.16, -0.12, zTop + 0.48);
      const ins2b = p(0.16, -0.12, zTop);
      const ins2t = p(0.16, -0.12, zTop + 0.48);
      const beacon = p(0, 0.16, zTop + 0.08);
      return (
        <g data-station-variant="substation">
          {plinth}
          <IsoBoxZ u={u} v={v} hw={0.44} hd={0.4} z0={plinthH} h={bodyH} topFill={tint} leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          {[-0.24, -0.08, 0.08, 0.24].map((uOff) => {
            const a = p(uOff, 0.4, plinthH + 0.56);
            const b = p(uOff, 0.4, plinthH + 0.12);
            return <line key={uOff} x1={a.x} y1={a.y} x2={b.x} y2={b.y} stroke="var(--kb-border)" strokeWidth="1.2" />;
          })}
          {[[ins1b, ins1t], [ins2b, ins2t]].map(([b, t], idx) => (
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

    case 8: {
      // 8: Twin Slim Silos linked by overhead catwalk pipe
      const rx = 13;
      const ry = 6.5;
      const drawCyl = (du: number, dv: number, h: number, key: string) => {
        const b = p(du, dv, plinthH + 0.02);
        const t = p(du, dv, plinthH + h);
        return (
          <g key={key}>
            <path d={`M ${b.x - rx} ${b.y} L ${t.x - rx} ${t.y} A ${rx} ${ry} 0 0 0 ${t.x + rx} ${t.y} L ${b.x + rx} ${b.y} A ${rx} ${ry} 0 0 1 ${b.x - rx} ${b.y} Z`} fill="var(--kb-iso-left)" stroke="var(--kb-border)" strokeWidth="1.15" />
            <path d={`M ${b.x} ${b.y + ry} L ${t.x} ${t.y + ry} A ${rx} ${ry} 0 0 0 ${t.x + rx} ${t.y} L ${b.x + rx} ${b.y} A ${rx} ${ry} 0 0 1 ${b.x} ${b.y + ry} Z`} fill="var(--kb-iso-right)" stroke="var(--kb-border)" strokeWidth="1" />
            <ellipse cx={t.x} cy={t.y} rx={rx} ry={ry} fill={tint} stroke="var(--kb-border)" strokeWidth="1.15" />
          </g>
        );
      };
      const t1 = p(-0.22, -0.14, plinthH + 1.18);
      const t2 = p(0.22, 0.14, plinthH + 1.18);
      return (
        <g data-station-variant="twin-silos">
          {plinth}
          {drawCyl(-0.22, -0.14, 1.18, "c1")}
          {drawCyl(0.22, 0.14, 0.98, "c2")}
          <line x1={t1.x} y1={t1.y} x2={t2.x} y2={t2.y + 4} stroke="var(--kb-border)" strokeWidth="2.4" />
          <circle cx={t1.x} cy={t1.y - 2} r="3.8" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
        </g>
      );
    }

    case 9: {
      // 9: Hyperboloid Cooling Tower
      const b = p(0, 0, plinthH + 0.04);
      const t = p(0, 0, plinthH + 1.28);
      const rb = 24;
      const rt = 17;
      return (
        <g data-station-variant="cooling-tower">
          {plinth}
          <path
            d={`M ${b.x - rb} ${b.y} Q ${b.x - 16} ${(b.y + t.y) / 2} ${t.x - rt} ${t.y} A ${rt} ${rt * 0.48} 0 0 0 ${t.x + rt} ${t.y} Q ${b.x + 16} ${(b.y + t.y) / 2} ${b.x + rb} ${b.y} A ${rb} ${rb * 0.48} 0 0 1 ${b.x - rb} ${b.y} Z`}
            fill="var(--kb-iso-left)"
            stroke="var(--kb-border)"
            strokeWidth="1.25"
          />
          <path
            d={`M ${b.x + 2} ${b.y + rb * 0.48} Q ${b.x + 12} ${(b.y + t.y) / 2} ${t.x + rt} ${t.y} Q ${b.x + 16} ${(b.y + t.y) / 2} ${b.x + rb} ${b.y} A ${rb} ${rb * 0.48} 0 0 1 ${b.x + 2} ${b.y + rb * 0.48} Z`}
            fill="var(--kb-iso-right)"
            opacity="0.7"
          />
          <ellipse cx={t.x} cy={t.y} rx={rt} ry={rt * 0.48} fill={tint} stroke="var(--kb-border)" strokeWidth="1.25" />
          <ellipse cx={t.x} cy={t.y} rx={rt * 0.68} ry={rt * 0.32} fill="var(--kb-surface-muted)" stroke="var(--kb-border)" strokeWidth="1" />
          <circle cx={t.x + rt - 3} cy={t.y - 2} r="3.6" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
        </g>
      );
    }

    case 10: {
      // 10: Elevated Water / Buffer Tower on 4 Stilts
      const legZ = plinthH + 0.62;
      const legs = [
        [p(-0.28, -0.28, plinthH), p(-0.24, -0.24, legZ)],
        [p(0.28, -0.28, plinthH), p(0.24, -0.24, legZ)],
        [p(-0.28, 0.28, plinthH), p(-0.24, 0.24, legZ)],
        [p(0.28, 0.28, plinthH), p(0.24, 0.24, legZ)],
      ];
      const beacon = p(0, 0, legZ + 0.64);
      return (
        <g data-station-variant="water-tower">
          {plinth}
          {legs.map(([a, b], idx) => (
            <line key={idx} x1={a.x} y1={a.y} x2={b.x} y2={b.y} stroke="var(--kb-border)" strokeWidth="2" />
          ))}
          <line x1={legs[2][0].x} y1={legs[2][0].y - 6} x2={legs[3][1].x} y2={legs[3][1].y + 4} stroke="var(--kb-border)" strokeWidth="1" opacity="0.7" />
          <IsoBoxZ u={u} v={v} hw={0.36} hd={0.36} z0={legZ} h={0.54} topFill={tint} leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          <IsoBoxZ u={u} v={v} hw={0.18} hd={0.18} z0={legZ + 0.54} h={0.12} topFill="var(--kb-iso-top)" leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          <circle cx={beacon.x} cy={beacon.y} r="3.8" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
        </g>
      );
    }

    case 11: {
      // 11: Quonset Barrel-Vault Hangar
      const fl = p(-0.44, 0.46, plinthH);
      const fr = p(0.44, 0.46, plinthH);
      const bl = p(-0.44, -0.46, plinthH);
      const br = p(0.44, -0.46, plinthH);
      const fTop = p(0, 0.46, plinthH + 1.05);
      const bTop = p(0, -0.46, plinthH + 1.05);
      const doorL = p(-0.22, 0.46, plinthH);
      const doorR = p(0.22, 0.46, plinthH);
      const doorT = p(0, 0.46, plinthH + 0.58);
      return (
        <g data-station-variant="hangar-arch">
          {plinth}
          {/* Curved barrel roof */}
          <path d={`M ${bl.x} ${bl.y} Q ${bTop.x} ${bTop.y} ${br.x} ${br.y} L ${fr.x} ${fr.y} Q ${fTop.x} ${fTop.y} ${fl.x} ${fl.y} Z`} fill={tint} stroke="var(--kb-border)" strokeWidth="1.25" />
          {/* Front arched gable wall */}
          <path d={`M ${fl.x} ${fl.y} Q ${fTop.x} ${fTop.y} ${fr.x} ${fr.y} Z`} fill="var(--kb-iso-left)" stroke="var(--kb-border)" strokeWidth="1.25" />
          {/* Arched bay door */}
          <path d={`M ${doorL.x} ${doorL.y} Q ${doorT.x} ${doorT.y} ${doorR.x} ${doorR.y} Z`} fill="var(--kb-surface-muted)" stroke="var(--kb-border)" strokeWidth="1.1" />
          <circle cx={bTop.x} cy={bTop.y + 8} r="3.8" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
        </g>
      );
    }

    case 12: {
      // 12: Solar Array Shed (battery base + 2 tilted roof PV panels)
      const baseH = 0.48;
      const zTop = plinthH + baseH;
      const panel1 = [p(-0.38, -0.32, zTop + 0.36), p(0.02, -0.32, zTop + 0.36), p(0.02, 0.32, zTop + 0.06), p(-0.38, 0.32, zTop + 0.06)];
      const panel2 = [p(0.08, -0.32, zTop + 0.36), p(0.44, -0.32, zTop + 0.36), p(0.44, 0.32, zTop + 0.06), p(0.08, 0.32, zTop + 0.06)];
      const beacon = p(0.34, 0.34, zTop + 0.04);
      return (
        <g data-station-variant="solar-array">
          {plinth}
          <IsoBoxZ u={u} v={v} hw={0.48} hd={0.44} z0={plinthH} h={baseH} topFill="var(--kb-iso-top)" leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          {[panel1, panel2].map((ptsArr, idx) => (
            <g key={idx}>
              <polygon points={isoPts(ptsArr)} fill={tint} stroke="var(--kb-border)" strokeWidth="1.2" strokeLinejoin="round" />
              <line x1={(ptsArr[0].x + ptsArr[3].x) / 2} y1={(ptsArr[0].y + ptsArr[3].y) / 2} x2={(ptsArr[1].x + ptsArr[2].x) / 2} y2={(ptsArr[1].y + ptsArr[2].y) / 2} stroke="var(--kb-border)" strokeWidth="0.8" opacity="0.7" />
            </g>
          ))}
          <circle cx={beacon.x} cy={beacon.y} r="3.8" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
        </g>
      );
    }

    case 13: {
      // 13: Pitched A-Frame Greenhouse / Lab
      const wallH = 0.56;
      const zEave = plinthH + wallH;
      const zPeak = zEave + 0.44;
      const hw = 0.44;
      const hd = 0.46;
      const roofLeft = [p(-hw, -hd, zEave), p(0, -hd, zPeak), p(0, hd, zPeak), p(-hw, hd, zEave)];
      const roofRight = [p(0, -hd, zPeak), p(hw, -hd, zEave), p(hw, hd, zEave), p(0, hd, zPeak)];
      const gable = [p(-hw, hd, zEave), p(0, hd, zPeak), p(hw, hd, zEave)];
      const beacon = p(0, -hd, zPeak + 0.04);
      return (
        <g data-station-variant="greenhouse-bay">
          {plinth}
          <IsoBoxZ u={u} v={v} hw={hw} hd={hd} z0={plinthH} h={wallH} topFill="var(--kb-iso-top)" leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          <polygon points={isoPts(roofLeft)} fill={tint} stroke="var(--kb-border)" strokeWidth="1.2" strokeLinejoin="round" />
          <polygon points={isoPts(roofRight)} fill={tint} opacity="0.65" stroke="var(--kb-border)" strokeWidth="1.2" strokeLinejoin="round" />
          <polygon points={isoPts(gable)} fill="var(--kb-iso-left)" stroke="var(--kb-border)" strokeWidth="1.2" strokeLinejoin="round" />
          <circle cx={beacon.x} cy={beacon.y} r="3.8" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
        </g>
      );
    }

    case 14: {
      // 14: Jib Crane Loading Yard
      const mastTop = p(-0.22, -0.18, plinthH + 1.32);
      const boomTip = p(0.36, 0.24, plinthH + 1.18);
      const hookPt = p(0.36, 0.24, plinthH + 0.66);
      return (
        <g data-station-variant="crane-yard">
          {plinth}
          {/* Crane pedestal + mast */}
          <IsoBoxZ u={u - 0.22} v={v - 0.18} hw={0.16} hd={0.16} z0={plinthH} h={1.25} topFill={tint} leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          {/* Jib boom + cable + hanging crate */}
          <line x1={mastTop.x} y1={mastTop.y} x2={boomTip.x} y2={boomTip.y} stroke="var(--kb-border)" strokeWidth="2.8" strokeLinecap="round" />
          <line x1={boomTip.x} y1={boomTip.y} x2={hookPt.x} y2={hookPt.y} stroke="var(--kb-border)" strokeWidth="1.2" strokeDasharray="2 2" />
          <IsoBoxZ u={u + 0.34} v={v + 0.22} hw={0.18} hd={0.18} z0={plinthH + 0.22} h={0.34} topFill={tint} leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          <circle cx={mastTop.x} cy={mastTop.y - 4} r="3.8" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
        </g>
      );
    }

    case 15: {
      // 15: Stepped Brutalist Data Vault
      const beacon = p(0, 0, plinthH + 0.96);
      return (
        <g data-station-variant="data-vault">
          {plinth}
          <IsoBoxZ u={u} v={v} hw={0.52} hd={0.52} z0={plinthH} h={0.42} topFill="var(--kb-iso-top)" leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          <IsoBoxZ u={u} v={v} hw={0.38} hd={0.38} z0={plinthH + 0.42} h={0.34} topFill="var(--kb-iso-top)" leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          <IsoBoxZ u={u} v={v} hw={0.24} hd={0.24} z0={plinthH + 0.76} h={0.2} topFill={tint} leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          <circle cx={beacon.x} cy={beacon.y} r="3.8" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
        </g>
      );
    }

    case 16: {
      // 16: Tapered Lighthouse / Beacon Tower
      const b = p(0, 0, plinthH + 0.02);
      const t = p(0, 0, plinthH + 1.18);
      const crown = p(0, 0, plinthH + 1.44);
      const rb = 20;
      const rt = 12;
      return (
        <g data-station-variant="beacon-tower">
          {plinth}
          <path d={`M ${b.x - rb} ${b.y} L ${t.x - rt} ${t.y} A ${rt} ${rt * 0.48} 0 0 0 ${t.x + rt} ${t.y} L ${b.x + rb} ${b.y} A ${rb} ${rb * 0.48} 0 0 1 ${b.x - rb} ${b.y} Z`} fill="var(--kb-iso-left)" stroke="var(--kb-border)" strokeWidth="1.2" />
          <path d={`M ${b.x} ${b.y + rb * 0.48} L ${t.x} ${t.y + rt * 0.48} A ${rt} ${rt * 0.48} 0 0 0 ${t.x + rt} ${t.y} L ${b.x + rb} ${b.y} A ${rb} ${rb * 0.48} 0 0 1 ${b.x} ${b.y + rb * 0.48} Z`} fill="var(--kb-iso-right)" opacity="0.7" />
          {/* Glowing lantern gallery */}
          <ellipse cx={t.x} cy={t.y} rx={rt + 4} ry={(rt + 4) * 0.48} fill="var(--kb-iso-top)" stroke="var(--kb-border)" strokeWidth="1.1" />
          <rect x={t.x - 8} y={crown.y} width="16" height={t.y - crown.y} fill={tint} stroke="var(--kb-border)" strokeWidth="1.1" />
          <polygon points={`${t.x - 10},${crown.y} ${t.x},${crown.y - 10} ${t.x + 10},${crown.y}`} fill="var(--kb-iso-right)" stroke="var(--kb-border)" strokeWidth="1.1" />
          <circle cx={t.x} cy={crown.y - 11} r="3.8" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
        </g>
      );
    }

    case 17: {
      // 17: Intermodal Shipping Container Stack (2 bottom + 1 cross-stacked top)
      const beacon = p(0, -0.06, plinthH + 0.88);
      return (
        <g data-station-variant="container-stack">
          {plinth}
          <IsoBoxZ u={u} v={v - 0.22} hw={0.48} hd={0.18} z0={plinthH} h={0.44} topFill="var(--kb-iso-top)" leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          <IsoBoxZ u={u} v={v + 0.2} hw={0.48} hd={0.18} z0={plinthH} h={0.44} topFill={tint} leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          <IsoBoxZ u={u - 0.04} v={v - 0.04} hw={0.2} hd={0.44} z0={plinthH + 0.44} h={0.44} topFill={tint} leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          <circle cx={beacon.x} cy={beacon.y} r="3.8" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
        </g>
      );
    }

    case 18: {
      // 18: Elevated Helipad Deck with Isometric H Circle + Wind Mast
      const deckZ = plinthH + 0.52;
      const center = p(0, 0, deckZ + 0.14);
      const mastB = p(-0.42, -0.42, deckZ + 0.14);
      const mastT = p(-0.42, -0.42, deckZ + 0.64);
      return (
        <g data-station-variant="helipad-deck">
          {plinth}
          <IsoBoxZ u={u} v={v} hw={0.28} hd={0.28} z0={plinthH} h={0.52} topFill="var(--kb-iso-top)" leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          <IsoBoxZ u={u} v={v} hw={0.54} hd={0.54} z0={deckZ} h={0.14} topFill={tint} leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          <ellipse cx={center.x} cy={center.y} rx="18" ry="9" fill="none" stroke="var(--kb-ink)" strokeWidth="1.2" opacity="0.7" />
          <text x={center.x} y={center.y + 3} textAnchor="middle" fill="var(--kb-ink)" fontFamily="var(--font-display)" fontSize="9.5" fontWeight="700">
            H
          </text>
          <line x1={mastB.x} y1={mastB.y} x2={mastT.x} y2={mastT.y} stroke="var(--kb-border)" strokeWidth="1.4" />
          <circle cx={mastT.x} cy={mastT.y} r="3.8" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
        </g>
      );
    }

    default: {
      // 19: Pipeline Pump Manifold (pump shed + 3 horizontal manifold pipes + drum)
      const zMid = plinthH + 0.56;
      const beacon = p(-0.18, -0.18, zMid + 0.42);
      const mastB = p(-0.18, -0.18, zMid);
      return (
        <g data-station-variant="pump-manifold">
          {plinth}
          <IsoBoxZ u={u - 0.14} v={v - 0.14} hw={0.32} hd={0.32} z0={plinthH} h={0.56} topFill={tint} leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          {[0.12, 0.28, 0.44].map((vOff) => {
            const a = p(-0.1, vOff, plinthH + 0.22);
            const b = p(0.46, vOff, plinthH + 0.22);
            return <line key={vOff} x1={a.x} y1={a.y} x2={b.x} y2={b.y} stroke="var(--kb-border)" strokeWidth="3.2" strokeLinecap="round" />;
          })}
          <IsoBoxZ u={u + 0.34} v={v + 0.26} hw={0.14} hd={0.22} z0={plinthH} h={0.4} topFill="var(--kb-iso-top)" leftFill="var(--kb-iso-left)" rightFill="var(--kb-iso-right)" cx={cx} cy={cy} />
          <line x1={mastB.x} y1={mastB.y} x2={beacon.x} y2={beacon.y} stroke="var(--kb-border)" strokeWidth="1.4" />
          <circle cx={beacon.x} cy={beacon.y} r="3.8" fill={dotColor} stroke="var(--kb-ink)" strokeWidth="0.9" />
        </g>
      );
    }
  }
}
