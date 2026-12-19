import { useCallback, useEffect, useState, type KeyboardEvent } from "react";
import { DeviceCard } from "./components/DeviceCard";
import { LogsCard } from "./components/LogsCard";
import { NodeCard } from "./components/NodeCard";
import { ProxyCard } from "./components/ProxyCard";
import { RewritePromptBanner } from "./components/RewritePromptBanner";
import { Topbar, type PanelTab } from "./components/Topbar";
import { usePanelController } from "./controller";

function parseTabFromHash(hash: string): PanelTab {
  const normalized = hash.replace(/^#/, "").trim().toLowerCase();
  return normalized === "node" ? "node" : "device";
}

export function App() {
  const {
    state,
    refreshAll,
    toggleWeb,
    updateRewrite,
    toggleExit,
    changeExitNode,
    choosePrompt,
    dismissPrompt,
    toggleAutoScroll,
    clearLogs,
  } = usePanelController();

  const [activeTab, setActiveTab] = useState<PanelTab>(() =>
    parseTabFromHash(window.location.hash),
  );

  useEffect(() => {
    const onHashChange = () => {
      setActiveTab(parseTabFromHash(window.location.hash));
    };
    window.addEventListener("hashchange", onHashChange);
    return () => {
      window.removeEventListener("hashchange", onHashChange);
    };
  }, []);

  const selectTab = useCallback((tab: PanelTab) => {
    setActiveTab(tab);
    const targetHash = `#${tab}`;
    if (window.location.hash.toLowerCase() !== targetHash) {
      window.location.hash = targetHash;
    }
  }, []);

  const onTabKeyDown = useCallback(
    (e: KeyboardEvent<HTMLButtonElement>) => {
      let next: PanelTab | null = null;
      if (e.key === "ArrowRight" || e.key === "ArrowLeft") {
        next = activeTab === "device" ? "node" : "device";
      } else if (e.key === "Home") {
        next = "device";
      } else if (e.key === "End") {
        next = "node";
      }
      if (next) {
        e.preventDefault();
        selectTab(next);
        document.getElementById(`tab-${next}`)?.focus();
      }
    },
    [activeTab, selectTab],
  );

  const nodeDotClass = state.status?.running
    ? state.status.state === "reconnecting"
      ? "mini-dot warn"
      : "mini-dot ok"
    : "mini-dot";

  return (
    <>
      <Topbar
        connection={state.connection}
        listen={state.status?.device?.listen}
        activeTab={activeTab}
        nodeDotClass={nodeDotClass}
        onSelectTab={selectTab}
        onTabKeyDown={onTabKeyDown}
        onRefresh={refreshAll}
      />
      <main className="container">
        <RewritePromptBanner
          active={state.prompt.active}
          busy={state.prompt.busy}
          error={state.prompt.error}
          onChoose={(enabled) => void choosePrompt(enabled)}
          onDismiss={dismissPrompt}
        />

        {activeTab === "device" ? (
          <div
            id="panel-device"
            role="tabpanel"
            aria-labelledby="tab-device"
            className="tab-panel"
          >
            <ProxyCard
              device={state.status?.device ?? null}
              webBusy={state.web.busy}
              webError={state.web.error}
              rewriteBusy={state.rewrite.busy}
              rewriteError={state.rewrite.error}
              exitData={state.exit.data}
              exitBusy={state.exit.busy}
              exitActionError={state.exit.actionError}
              exitDraftNode={state.exit.draftNode}
              onToggleWeb={() => void toggleWeb()}
              onUpdateRewrite={updateRewrite}
              onToggleExit={() => void toggleExit()}
              onChangeExitNode={(node) => void changeExitNode(node)}
            />
            <DeviceCard device={state.status?.device ?? null} />
            <LogsCard
              lines={state.logs.lines}
              streamState={state.logs.streamState}
              autoScroll={state.logs.autoScroll}
              onToggleAutoScroll={toggleAutoScroll}
              onClear={clearLogs}
            />
          </div>
        ) : (
          <div
            id="panel-node"
            role="tabpanel"
            aria-labelledby="tab-node"
            className="tab-panel"
          >
            <NodeCard status={state.status} />
          </div>
        )}
      </main>
    </>
  );
}
