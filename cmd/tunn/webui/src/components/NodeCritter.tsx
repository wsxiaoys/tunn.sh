export interface NodeCritterProps {
  seed?: string;
}

function hashSeed(input: string): number {
  let h = 2166136261;
  for (let i = 0; i < input.length; i++) {
    h ^= input.charCodeAt(i);
    h = Math.imul(h, 16777619);
  }
  return h >>> 0;
}

const ACCENTS = [
  "var(--kb-signal)",
  "var(--kb-ok)",
  "var(--kb-info)",
  "var(--kb-warn)",
];

export function NodeCritter({ seed = "local-node" }: NodeCritterProps) {
  const h = hashSeed(seed || "local-node");
  const accent = ACCENTS[h % ACCENTS.length];
  const eyeStyle = (h >> 3) % 3;
  const antennaStyle = (h >> 6) % 3;
  const grillBars = 2 + ((h >> 9) % 3);

  return (
    <div className="critter-frame" aria-hidden="true">
      <svg width="52" height="52" viewBox="0 0 52 52" fill="none">
        {/* Antenna */}
        {antennaStyle === 0 && (
          <>
            <line
              x1="26"
              y1="5"
              x2="26"
              y2="13"
              stroke="var(--kb-ink)"
              strokeWidth="2"
            />
            <circle cx="26" cy="4.5" r="3" fill={accent} stroke="var(--kb-ink)" strokeWidth="1.5" />
          </>
        )}
        {antennaStyle === 1 && (
          <>
            <line x1="19" y1="6" x2="22" y2="13" stroke="var(--kb-ink)" strokeWidth="2" />
            <line x1="33" y1="6" x2="30" y2="13" stroke="var(--kb-ink)" strokeWidth="2" />
            <rect x="17" y="4" width="4" height="4" fill={accent} stroke="var(--kb-ink)" strokeWidth="1.2" />
            <rect x="31" y="4" width="4" height="4" fill={accent} stroke="var(--kb-ink)" strokeWidth="1.2" />
          </>
        )}
        {antennaStyle === 2 && (
          <polygon
            points="26,4 32,13 20,13"
            fill={accent}
            stroke="var(--kb-ink)"
            strokeWidth="1.5"
          />
        )}

        {/* Chassis body */}
        <rect
          x="10"
          y="13"
          width="32"
          height="28"
          fill="var(--kb-surface-muted)"
          stroke="var(--kb-ink)"
          strokeWidth="2"
        />

        {/* Side lugs */}
        <rect x="6" y="21" width="4" height="10" fill={accent} stroke="var(--kb-ink)" strokeWidth="1.5" />
        <rect x="42" y="21" width="4" height="10" fill={accent} stroke="var(--kb-ink)" strokeWidth="1.5" />

        {/* Visor / Eyes */}
        <rect
          x="15"
          y="18"
          width="22"
          height="10"
          fill="var(--kb-surface)"
          stroke="var(--kb-ink)"
          strokeWidth="1.5"
        />
        {eyeStyle === 0 && (
          <>
            <circle cx="21" cy="23" r="2.6" fill={accent} />
            <circle cx="31" cy="23" r="2.6" fill={accent} />
          </>
        )}
        {eyeStyle === 1 && (
          <>
            <rect x="18" y="20.5" width="6" height="5" fill={accent} />
            <rect x="28" y="20.5" width="6" height="5" fill={accent} />
          </>
        )}
        {eyeStyle === 2 && (
          <rect x="18" y="21.5" width="16" height="3" fill={accent} />
        )}

        {/* Speaker grill */}
        {Array.from({ length: grillBars }).map((_, idx) => {
          const step = 18 / grillBars;
          const x = 17 + idx * step;
          return (
            <rect
              key={idx}
              x={x}
              y="32"
              width={Math.max(3, step - 3)}
              height="4"
              fill="var(--kb-ink)"
            />
          );
        })}

        {/* Feet */}
        <rect x="15" y="41" width="7" height="5" fill="var(--kb-ink)" />
        <rect x="30" y="41" width="7" height="5" fill="var(--kb-ink)" />
      </svg>
    </div>
  );
}
