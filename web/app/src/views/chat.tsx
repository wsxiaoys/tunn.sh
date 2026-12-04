import { useEffect, useRef, useState } from "preact/hooks";
import { ChatController, type ConversationSource } from "../net/chat";
import { type ConversationMessage, toolSummary } from "../net/conversation";
import type { AgentStatus } from "../proto/webproto";
import { Icon } from "./icons";
import { markdown } from "./markdown";

const POLL_MS = 2000;
const STICK_BOTTOM_PX = 96;

/** Desktop AI Chat view over the ctrl stream: prose messages, collapsed thinking, tool count, composer. */
export function ChatView(p: { source: ConversationSource; tabId: string; onFallback: () => void }) {
  const [, setTick] = useState(0);
  const ctrlRef = useRef<ChatController | null>(null);
  if (!ctrlRef.current) {
    ctrlRef.current = new ChatController(p.source, () => setTick((t) => t + 1), p.tabId);
  }
  const ctrl = ctrlRef.current;

  const fallbackRef = useRef(p.onFallback);
  fallbackRef.current = p.onFallback;
  const fallbackCalled = useRef(false);

  const listRef = useRef<HTMLDivElement>(null);
  const fieldRef = useRef<HTMLTextAreaElement>(null);
  const stickRef = useRef(true);
  const firstTab = useRef(true);

  // Poll immediately on mount, then every 2 s; dispose on unmount.
  useEffect(() => {
    void ctrl.poll();
    const id = window.setInterval(() => {
      if (document.visibilityState === "visible") void ctrl.poll();
    }, POLL_MS);
    return () => {
      window.clearInterval(id);
      ctrl.dispose();
    };
  }, [ctrl]);

  // Follow tab changes after initial mount.
  useEffect(() => {
    if (firstTab.current) {
      firstTab.current = false;
      return;
    }
    fallbackCalled.current = false;
    ctrl.retarget(p.tabId);
  }, [ctrl, p.tabId]);

  // Fall back to the raw terminal once when the node reports unavailable.
  useEffect(() => {
    if (ctrl.phase === "unavailable" && !fallbackCalled.current) {
      fallbackCalled.current = true;
      fallbackRef.current();
    }
  }, [ctrl.phase]);

  // Keep scrolled to the newest message when the reader is already near the bottom.
  const messages = ctrl.messages;
  const lastMsg = messages[messages.length - 1];
  const scrollKey = `${messages.length}:${lastMsg?.id ?? ""}:${lastMsg?.text.length ?? 0}`;
  useEffect(() => {
    const el = listRef.current;
    if (!el || !stickRef.current) return;
    el.scrollTop = el.scrollHeight;
  }, [scrollKey]);

  // Auto-grow the composer textarea up to a few lines.
  useEffect(() => {
    const f = fieldRef.current;
    if (!f) return;
    f.style.height = "auto";
    f.style.height = `${Math.min(f.scrollHeight, 140)}px`;
  }, [ctrl.draft]);

  function onScroll() {
    const el = listRef.current;
    if (!el) return;
    stickRef.current = el.scrollHeight - el.scrollTop - el.clientHeight <= STICK_BOTTOM_PX;
  }

  function submit() {
    if (ctrl.sendDisabled) return;
    stickRef.current = true;
    void ctrl.send();
  }

  const isError = ctrl.note.length > 0 && !ctrl.blocked;
  const noteText =
    ctrl.note || (ctrl.blocked ? "Waiting in terminal — open the terminal to answer." : "");

  return (
    <div class="chat">
      {ctrl.blocked && (
        <div class="chat-blocked" role="status">
          <span>{blockedLabel(ctrl.status)}</span>
          <button type="button" class="primary" onClick={p.onFallback}>
            Open Terminal
          </button>
        </div>
      )}

      {messages.length === 0 ? (
        <div class="chat-empty">
          <p>
            {ctrl.phase === "failed"
              ? "Could not load the conversation."
              : ctrl.phase === "loading"
                ? "Loading conversation…"
                : "No messages yet."}
          </p>
          {ctrl.phase === "failed" && (
            <button type="button" onClick={p.onFallback}>
              Open Terminal
            </button>
          )}
        </div>
      ) : (
        <div class="chat-list" ref={listRef} onScroll={onScroll}>
          <div class="chat-list-inner">
            {messages.map((m) =>
              m.role === "user" ? (
                <div key={m.id} class="chat-msg chat-user">
                  <ChatMarkdown text={m.text} />
                </div>
              ) : (
                <AssistantRow key={m.id} message={m} />
              ),
            )}
          </div>
        </div>
      )}

      <div class="chat-composer">
        {noteText && (
          <div class={"chat-note" + (isError ? " bad" : "")} role={isError ? "alert" : "status"}>
            {noteText}
          </div>
        )}
        <form
          class="chat-form"
          onSubmit={(e) => {
            e.preventDefault();
            submit();
          }}
        >
          <textarea
            ref={fieldRef}
            rows={1}
            value={ctrl.draft}
            disabled={ctrl.blocked}
            placeholder={ctrl.blocked ? "Waiting in terminal…" : "Message…"}
            onInput={(e) => ctrl.setDraft(e.currentTarget.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter" && !e.shiftKey && !e.isComposing) {
                e.preventDefault();
                submit();
              }
            }}
          />
          <button
            type="submit"
            class="chat-send"
            aria-label="Send"
            title="Send (Enter)"
            disabled={ctrl.sendDisabled}
          >
            <Icon name="send" />
          </button>
        </form>
      </div>
    </div>
  );
}

function AssistantRow({ message }: { message: ConversationMessage }) {
  const [open, setOpen] = useState(false);
  const tools = toolSummary(message.toolCalls);
  return (
    <div class="chat-msg chat-assistant">
      {message.thinking && (
        <div class="chat-thinking">
          <button
            type="button"
            class="chat-thinking-toggle"
            aria-expanded={open}
            onClick={() => setOpen((v) => !v)}
          >
            <Icon name="chevron-right" />
            <span>Thinking</span>
          </button>
          {open && <div class="chat-thinking-body">{message.thinking}</div>}
        </div>
      )}
      {tools && <div class="chat-tool">{tools}</div>}
      {message.text && <ChatMarkdown text={message.text} />}
    </div>
  );
}

function ChatMarkdown({ text }: { text: string }) {
  const box = useRef<HTMLDivElement>(null);

  useEffect(() => {
    let alive = true;
    void markdown().then((md) => {
      if (!alive || !box.current) return;
      box.current.innerHTML = md.render(text);
      for (const a of box.current.querySelectorAll<HTMLAnchorElement>("a[href]")) {
        if (/^[a-z][a-z0-9+.-]*:/i.test(a.getAttribute("href") ?? "")) {
          a.target = "_blank";
          a.rel = "noopener noreferrer";
        }
      }
    });
    return () => {
      alive = false;
    };
  }, [text]);

  function onClick(e: MouseEvent) {
    const t = e.target as HTMLElement;
    const copyBtn = t.closest(".md-copy");
    if (!copyBtn) return;
    const code = copyBtn.closest(".md-code")?.querySelector("code")?.textContent ?? "";
    void navigator.clipboard?.writeText(code).then(
      () => {
        copyBtn.textContent = "Copied";
        window.setTimeout(() => (copyBtn.textContent = "Copy"), 1500);
      },
      () => {},
    );
  }

  return <article class="prose" ref={box} onClick={onClick} />;
}

function blockedLabel(status: AgentStatus | undefined): string {
  if (status?.msg) return status.msg;
  switch (status?.kind) {
    case "permission":
      return "Waiting for permission in terminal";
    case "question":
      return "Waiting for an answer in terminal";
    case "auth":
      return "Waiting for authentication in terminal";
    default:
      return "Waiting in terminal";
  }
}
