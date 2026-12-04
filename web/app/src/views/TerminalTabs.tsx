// Desktop-only muxer tab strip: tab switching, agent status dots, close, and a
// per-workspace new-tab harness menu.
import { useEffect, useState } from "preact/hooks";
import type { TabAction } from "../net/ctrl";
import type { TermState } from "../proto/webproto";
import { Icon } from "./icons";
import { defaultNewTabHarness, newTabHarnesses, tabGroups, tabStripModel } from "./tabs";

export interface TerminalTabsProps {
  state: TermState | null;
  onAction: (
    action: TabAction,
    opts?: { id?: string; workspace?: string; harness?: string },
  ) => void;
}

interface MenuAnchor {
  key: string;
  workspace?: string;
  top: number;
  left: number;
}

const MENU_WIDTH = 180;

export function TerminalTabs({ state, onAction }: TerminalTabsProps) {
  const [menu, setMenu] = useState<MenuAnchor | null>(null);
  const entries = tabStripModel(state);

  useEffect(() => {
    if (!menu) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      e.preventDefault();
      e.stopPropagation();
      setMenu(null);
    };
    window.addEventListener("keydown", onKey, true);
    return () => window.removeEventListener("keydown", onKey, true);
  }, [menu]);

  if (entries.length === 0) return null;

  const groups = tabGroups(state);
  const grouped = groups.length > 1 || groups[0]?.workspace !== undefined;
  const canClose = entries.length > 1;
  const defaultHarness = defaultNewTabHarness(state);

  function toggleMenu(key: string, workspace: string | undefined, btn: HTMLButtonElement) {
    if (menu?.key === key) {
      setMenu(null);
      return;
    }
    // Position fixed against the trigger so horizontal overflow on the strip
    // never clips the dropdown.
    const r = btn.getBoundingClientRect();
    const left = Math.max(8, Math.min(r.left, window.innerWidth - MENU_WIDTH - 8));
    setMenu({ key, workspace, top: r.bottom + 4, left });
  }

  function pickHarness(harness: string) {
    if (!menu) return;
    const workspace = menu.workspace;
    setMenu(null);
    onAction("new", { harness, workspace });
  }

  return (
    <nav class="tabstrip" aria-label="Terminal tabs">
      <div class="tabstrip-track">
        {groups.map((group, idx) => {
          const groupKey = group.workspace ?? String(idx);
          return (
            <div key={groupKey} class={"tabstrip-group" + (grouped ? " grouped" : "")}>
              {grouped && group.workspace && (
                <span class="tabstrip-ws" title={group.workspace}>
                  {group.workspace}
                </span>
              )}
              {group.tabs.map((entry) => (
                <div key={entry.id} class={"tabstrip-item" + (entry.active ? " active" : "")}>
                  <button
                    type="button"
                    class="tabstrip-tab"
                    aria-current={entry.active ? "true" : undefined}
                    title={entry.label}
                    onClick={() => onAction("select", { id: entry.id })}
                  >
                    {entry.dot && <span class={"tab-dot " + entry.dot} aria-hidden="true" />}
                    <span class="tabstrip-title">{entry.title}</span>
                  </button>
                  {canClose && (
                    <button
                      type="button"
                      class="tabstrip-close"
                      aria-label={`Close ${entry.title}`}
                      title={`Close ${entry.title}`}
                      onClick={() => onAction("close", { id: entry.id })}
                    >
                      <Icon name="close" />
                    </button>
                  )}
                </div>
              ))}
              <button
                type="button"
                class="tabstrip-add"
                aria-label={group.workspace ? `New tab in ${group.workspace}` : "New tab"}
                title={group.workspace ? `New tab in ${group.workspace}` : "New tab"}
                aria-expanded={menu?.key === groupKey}
                aria-haspopup="menu"
                onClick={(e) => toggleMenu(groupKey, group.workspace, e.currentTarget)}
              >
                <Icon name="plus" />
              </button>
            </div>
          );
        })}
      </div>
      {menu && (
        <>
          <div class="tabstrip-scrim" onClick={() => setMenu(null)} />
          <div
            class="tabstrip-menu"
            role="menu"
            style={{ top: `${menu.top}px`, left: `${menu.left}px` }}
          >
            <button type="button" role="menuitem" onClick={() => pickHarness("")}>
              <Icon name="terminal" />
              <span>Shell</span>
            </button>
            <div class="tabstrip-sep" role="separator" />
            {newTabHarnesses.map((choice) => {
              const isDefault = choice.harness === defaultHarness;
              return (
                <button
                  key={choice.harness}
                  type="button"
                  role="menuitem"
                  class={isDefault ? "default" : undefined}
                  onClick={() => pickHarness(choice.harness)}
                >
                  <span class="tabstrip-menu-label">{choice.label}</span>
                  {isDefault && <Icon name="check" />}
                </button>
              );
            })}
          </div>
        </>
      )}
    </nav>
  );
}
