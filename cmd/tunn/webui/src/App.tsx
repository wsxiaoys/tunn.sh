import { LogsCard } from "./components/LogsCard";
import { ProxyCard } from "./components/ProxyCard";
import { RewritePromptBanner } from "./components/RewritePromptBanner";
import { StatusRow } from "./components/StatusRow";
import { Topbar } from "./components/Topbar";
import { usePanelController } from "./controller";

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

  return (
    <>
      <Topbar
        connection={state.connection}
        listen={state.status?.device?.listen}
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
        <StatusRow status={state.status} />
        <LogsCard
          lines={state.logs.lines}
          streamState={state.logs.streamState}
          autoScroll={state.logs.autoScroll}
          onToggleAutoScroll={toggleAutoScroll}
          onClear={clearLogs}
        />
      </main>
    </>
  );
}
