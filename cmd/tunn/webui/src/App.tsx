import { useCallback, useEffect, useMemo, useRef, useState, type KeyboardEvent } from "react";
import { DeviceCard } from "./components/DeviceCard";
import { LogsCard, type LogSourceOption } from "./components/LogsCard";
import { NodeCard } from "./components/NodeCard";
import { NodeExtensionsCard } from "./components/NodeExtensionsCard";
import { ProxyCard } from "./components/ProxyCard";
import { RewritePromptBanner } from "./components/RewritePromptBanner";
import { Topbar, type PanelTab } from "./components/Topbar";
import { TopologyView } from "./components/TopologyView";
import { usePanelController } from "./controller";
import { useTheme } from "./theme";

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
    setNodeLogSource,
  } = usePanelController(activeTab);

  const showDeviceTab =
    !state.status?.room_roles ||
    state.status.room_roles.device ||
    Boolean(state.status.device?.running);
  const showNodeTab =
    !state.status?.room_roles ||
    state.status.room_roles.node ||
    Boolean(state.status.running);

  const visibleTabs = useMemo<PanelTab[]>(() => {
    const tabs: PanelTab[] = ["topology"];
    if (showDeviceTab) tabs.push("device");
    if (showNodeTab) tabs.push("node");
    return tabs;
  }, [showDeviceTab, showNodeTab]);

  const effectiveTab: PanelTab =
    (activeTab === "device" && !showDeviceTab) ||
    (activeTab === "node" && !showNodeTab)
      ? "topology"
      : activeTab;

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
    if (state.status.running && !state.status.device?.running && showNodeTab) {
      userSelectedTabRef.current = true;
      setActiveTab("node");
    } else {
      userSelectedTabRef.current = true;
    }
  }, [state.status, showNodeTab]);

  // Fall back to Topology when the active tab becomes hidden (including via #device / #node hash).
  useEffect(() => {
    if (
      (activeTab === "device" && !showDeviceTab) ||
      (activeTab === "node" && !showNodeTab)
    ) {
      setActiveTab("topology");
      if (parseTabFromHash(window.location.hash) === activeTab) {
        window.history.replaceState(null, "", "#topology");
      }
    }
  }, [activeTab, showDeviceTab, showNodeTab]);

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
      const idx = visibleTabs.indexOf(effectiveTab);
      if (idx < 0 || visibleTabs.length === 0) return;
      let next: PanelTab | null = null;
      if (e.key === "ArrowRight") {
        next = visibleTabs[(idx + 1) % visibleTabs.length];
      } else if (e.key === "ArrowLeft") {
        next = visibleTabs[(idx - 1 + visibleTabs.length) % visibleTabs.length];
      } else if (e.key === "Home") {
        next = visibleTabs[0];
      } else if (e.key === "End") {
        next = visibleTabs[visibleTabs.length - 1];
      }
      if (next) {
        e.preventDefault();
        selectTab(next);
        document.getElementById(`tab-${next}`)?.focus();
      }
    },
    [effectiveTab, selectTab, visibleTabs],
  );

  const deviceDotClass = state.status?.device?.running
    ? "mini-dot ok"
    : "mini-dot";

  const nodeDotClass = state.status?.running
    ? state.status.state === "reconnecting"
      ? "mini-dot warn"
      : "mini-dot ok"
    : "mini-dot";

  const nodeLogSourceOptions = useMemo<LogSourceOption[]>(() => {
    const opts: LogSourceOption[] = [{ value: "node", label: "Node" }];
    const exts = state.status?.extensions;
    const liveNames =
      exts && typeof exts === "object" ? Object.keys(exts).sort() : [];
    for (const name of liveNames) {
      opts.push({ value: `ext:${name}`, label: `ext:${name}` });
    }
    const cur = state.nodeLogs.source;
    if (cur !== "node" && !opts.some((o) => o.value === cur)) {
      opts.push({ value: cur, label: `${cur} (offline)`, offline: true });
    }
    return opts;
  }, [state.status?.extensions, state.nodeLogs.source]);

  return (
    <>
      <Topbar
        connection={state.connection}
        listen={state.status?.device?.listen}
        activeTab={effectiveTab}
        showDeviceTab={showDeviceTab}
        showNodeTab={showNodeTab}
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

        {effectiveTab === "topology" ? (
          <TopologyView
            status={state.status}
            exitData={state.exit.data}
            pingResults={state.ping.results}
            pingBusyTargets={state.ping.busyTargets}
            pingErrors={state.ping.errors}
            onPingNode={(target) => void pingNode(target)}
          />
        ) : effectiveTab === "device" ? (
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
                <DeviceCard device={state.status?.device ?? null} />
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
              <div className="node-left-col">
                <NodeCard status={state.status} />
                <NodeExtensionsCard extensions={state.status?.extensions} />
              </div>
              <LogsCard
                title="Node Logs"
                lines={state.nodeLogs.lines}
                streamState={state.nodeLogs.streamState}
                autoScroll={state.nodeLogs.autoScroll}
                sourceOptions={nodeLogSourceOptions}
                selectedSource={state.nodeLogs.source}
                onSelectSource={setNodeLogSource}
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
