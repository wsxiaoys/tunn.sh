import { BrowserProxyCard } from "./components/BrowserProxyCard";
import { ExitProxyCard } from "./components/ExitProxyCard";
import { LogsCard } from "./components/LogsCard";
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
        <BrowserProxyCard
          device={state.status?.device ?? null}
          webBusy={state.web.busy}
          webError={state.web.error}
          rewriteBusy={state.rewrite.busy}
          rewriteError={state.rewrite.error}
          onToggleWeb={() => void toggleWeb()}
          onUpdateRewrite={updateRewrite}
        />
        <ExitProxyCard
          exitData={state.exit.data}
          busy={state.exit.busy}
          actionError={state.exit.actionError}
          draftNode={state.exit.draftNode}
          onToggleExit={() => void toggleExit()}
          onChangeNode={(node) => void changeExitNode(node)}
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
