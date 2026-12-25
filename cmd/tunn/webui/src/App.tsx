import { useCallback, useEffect, useRef, useState, type KeyboardEvent } from "react";
import { DeviceCard } from "./components/DeviceCard";
import { LogsCard } from "./components/LogsCard";
import { NodeCard } from "./components/NodeCard";
import { NodeConfigCard } from "./components/NodeConfigCard";
import { ProxyCard } from "./components/ProxyCard";
import { RewritePromptBanner } from "./components/RewritePromptBanner";
import { Topbar, type PanelTab } from "./components/Topbar";
import { TopologyView } from "./components/TopologyView";
import { usePanelController } from "./controller";
import { useTheme } from "./theme";

const TAB_ORDER: PanelTab[] = ["topology", "device", "node"];

function parseTabFromHash(hash: string): PanelTab {
  const normalized = hash.replace(/^#/, "").trim().toLowerCase();
  if (normalized === "device" || normalized === "node" || normalized === "topology") {
    return normalized;
  }
  return "topology";
}

export function App() {
  const { pref: themePref, setThemePref } = useTheme();

  const [activeTab, setActiveTab] = useState<PanelTab>(() =>
    parseTabFromHash(window.location.hash),
  );
  const userSelectedTabRef = useRef(Boolean(window.location.hash));

  const {
    state,
    refreshAll,
    toggleWeb,
    updateRewrite,
    toggleExit,
    changeExitNode,
    pingNode,
    choosePrompt,
    dismissPrompt,
    toggleAutoScroll,
    clearLogs,
    toggleNodeAutoScroll,
    clearNodeLogs,
    startNode,
    stopNode,
    reloadNode,
    updateNodeConfig,
    startDevice,
    stopDevice,
  } = usePanelController(activeTab);

  useEffect(() => {
    const onHashChange = () => {
      userSelectedTabRef.current = true;
      setActiveTab(parseTabFromHash(window.location.hash));
    };
    window.addEventListener("hashchange", onHashChange);
    return () => {
      window.removeEventListener("hashchange", onHashChange);
    };
  }, []);

  // Smart default tab selection when no URL hash was given and the machine
  // is running in pure-Node mode (Node running, Device stopped).
  useEffect(() => {
    if (userSelectedTabRef.current || !state.status) return;
    if (state.status.running && !state.status.device?.running) {
      userSelectedTabRef.current = true;
      setActiveTab("node");
    } else {
      userSelectedTabRef.current = true;
    }
  }, [state.status]);

  const selectTab = useCallback((tab: PanelTab) => {
    userSelectedTabRef.current = true;
    setActiveTab(tab);
    const targetHash = `#${tab}`;
    if (window.location.hash.toLowerCase() !== targetHash) {
      window.history.replaceState(null, "", targetHash);
    }
  }, []);

  const onTabKeyDown = useCallback(
    (e: KeyboardEvent<HTMLButtonElement>) => {
      const idx = TAB_ORDER.indexOf(activeTab);
      let next: PanelTab | null = null;
      if (e.key === "ArrowRight") {
        next = TAB_ORDER[(idx + 1) % TAB_ORDER.length];
      } else if (e.key === "ArrowLeft") {
        next = TAB_ORDER[(idx - 1 + TAB_ORDER.length) % TAB_ORDER.length];
      } else if (e.key === "Home") {
        next = TAB_ORDER[0];
      } else if (e.key === "End") {
        next = TAB_ORDER[TAB_ORDER.length - 1];
      }
      if (next) {
        e.preventDefault();
        selectTab(next);
        document.getElementById(`tab-${next}`)?.focus();
      }
    },
    [activeTab, selectTab],
  );

  const deviceDotClass = state.status?.device?.running
    ? "mini-dot ok"
    : "mini-dot";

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
        deviceDotClass={deviceDotClass}
        nodeDotClass={nodeDotClass}
        themePref={themePref}
        onSelectTab={selectTab}
        onTabKeyDown={onTabKeyDown}
        onChangeTheme={setThemePref}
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

        {activeTab === "topology" ? (
          <TopologyView
            status={state.status}
            exitData={state.exit.data}
            pingResults={state.ping.results}
            pingBusyTargets={state.ping.busyTargets}
            pingErrors={state.ping.errors}
            onPingNode={(target) => void pingNode(target)}
          />
        ) : activeTab === "device" ? (
          <div
            id="panel-device"
            role="tabpanel"
            aria-labelledby="tab-device"
            className="tab-panel"
          >
            <div className="device-grid">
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
              <div className="device-right-col">
                <DeviceCard
                  device={state.status?.device ?? null}
                  actionBusy={state.deviceAction.busy}
                  actionError={state.deviceAction.error}
                  onStart={() => void startDevice()}
                  onStop={() => void stopDevice()}
                />
                <LogsCard
                  title="Device Logs"
                  lines={state.logs.lines}
                  streamState={state.logs.streamState}
                  autoScroll={state.logs.autoScroll}
                  onToggleAutoScroll={toggleAutoScroll}
                  onClear={clearLogs}
                />
              </div>
            </div>
          </div>
        ) : (
          <div
            id="panel-node"
            role="tabpanel"
            aria-labelledby="tab-node"
            className="tab-panel"
          >
            <div className="device-grid">
              <div className="device-right-col">
                <NodeCard
                  status={state.status}
                  actionBusy={state.nodeAction.busy}
                  actionError={state.nodeAction.error}
                  onStart={() => void startNode()}
                  onStop={() => void stopNode()}
                  onReload={() => void reloadNode()}
                />
                <NodeConfigCard
                  config={state.nodeConfig.data}
                  busy={state.nodeConfig.busy}
                  error={state.nodeConfig.error}
                  saved={state.nodeConfig.saved}
                  onUpdate={updateNodeConfig}
                />
              </div>
              <LogsCard
                title="Node Logs"
                lines={state.nodeLogs.lines}
                streamState={state.nodeLogs.streamState}
                autoScroll={state.nodeLogs.autoScroll}
                onToggleAutoScroll={toggleNodeAutoScroll}
                onClear={clearNodeLogs}
              />
            </div>
          </div>
        )}
      </main>
    </>
  );
}
