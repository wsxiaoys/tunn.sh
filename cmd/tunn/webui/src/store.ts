import type { ExitStatus, RewritePrompt, StatusReport } from "./api";

export type ConnectionState = "connecting" | "ok" | "error";
export type StreamState = "connecting" | "live" | "reconnecting";

export interface AppState {
  connection: ConnectionState;
  status: StatusReport | null;
  web: {
    busy: boolean;
    error: string;
  };
  exit: {
    data: ExitStatus | null;
    busy: boolean;
    actionError: string;
    draftNode: string;
    lastNodesSignature: string;
  };
  rewrite: {
    busy: boolean;
    error: string;
  };
  prompt: {
    active: RewritePrompt | null;
    busy: boolean;
    error: string;
  };
  logs: {
    lines: string[];
    streamState: StreamState;
    autoScroll: boolean;
  };
}

export const initialState: AppState = {
  connection: "connecting",
  status: null,
  web: {
    busy: false,
    error: "",
  },
  exit: {
    data: null,
    busy: false,
    actionError: "",
    draftNode: "",
    lastNodesSignature: "",
  },
  rewrite: {
    busy: false,
    error: "",
  },
  prompt: {
    active: null,
    busy: false,
    error: "",
  },
  logs: {
    lines: [],
    streamState: "connecting",
    autoScroll: true,
  },
};

export type Action =
  | { type: "STATUS_LOADED"; data: StatusReport }
  | { type: "STATUS_ERROR" }
  | { type: "WEB_TOGGLE_START" }
  | { type: "WEB_TOGGLE_DONE" }
  | { type: "WEB_TOGGLE_ERROR"; error: string }
  | { type: "EXIT_FETCHED"; data: ExitStatus }
  | { type: "EXIT_POST_START" }
  | { type: "EXIT_POST_SUCCESS"; data: ExitStatus }
  | { type: "EXIT_POST_ERROR"; error: string }
  | { type: "EXIT_POST_FINALLY" }
  | { type: "EXIT_SELECT_DRAFT"; node: string }
  | { type: "REWRITE_START" }
  | { type: "REWRITE_DONE" }
  | { type: "REWRITE_ERROR"; error: string }
  | { type: "PROMPT_LOADED"; prompt: RewritePrompt }
  | { type: "PROMPT_DISMISS" }
  | { type: "PROMPT_CHOICE_START" }
  | { type: "PROMPT_CHOICE_ERROR"; error: string }
  | { type: "LOGS_OPEN" }
  | { type: "LOGS_LINE"; line: string }
  | { type: "LOGS_ERROR" }
  | { type: "LOGS_CLEAR" }
  | { type: "LOGS_TOGGLE_AUTOSCROLL" };

function applyExitData(
  prev: AppState["exit"],
  ex: ExitStatus,
  overrides?: Partial<Pick<AppState["exit"], "busy" | "actionError">>,
): AppState["exit"] {
  const nextBusy = overrides?.busy ?? prev.busy;
  const nextActionError = overrides?.actionError ?? prev.actionError;

  const relayNodes = Array.isArray(ex.nodes)
    ? ex.nodes.filter((n) => Boolean(n && n.relay && n.name))
    : [];
  const nodesSig = JSON.stringify(
    relayNodes.map((n) => [n.name, Boolean(n.online), n.nat || ""]),
  );

  let draftNode = prev.draftNode;
  if (nodesSig !== prev.lastNodesSignature) {
    if (relayNodes.length === 0) {
      draftNode = "";
    } else if (
      ex.selected_node &&
      relayNodes.some((n) => n.name === ex.selected_node)
    ) {
      draftNode = ex.selected_node;
    } else if (
      prev.draftNode &&
      relayNodes.some((n) => n.name === prev.draftNode)
    ) {
      draftNode = prev.draftNode;
    } else {
      draftNode = relayNodes[0].name;
    }
  } else if (
    ex.selected_node &&
    relayNodes.some((n) => n.name === ex.selected_node) &&
    !nextBusy
  ) {
    draftNode = ex.selected_node;
  }

  return {
    data: ex,
    busy: nextBusy,
    actionError: nextActionError,
    draftNode,
    lastNodesSignature: nodesSig,
  };
}

export function reducer(state: AppState, action: Action): AppState {
  switch (action.type) {
    case "STATUS_LOADED": {
      const nextExit = action.data.device?.exit
        ? applyExitData(state.exit, action.data.device.exit)
        : state.exit;
      return {
        ...state,
        connection: "ok",
        status: action.data,
        exit: nextExit,
      };
    }

    case "STATUS_ERROR":
      return {
        ...state,
        connection: "error",
      };

    case "WEB_TOGGLE_START":
      return {
        ...state,
        web: { busy: true, error: "" },
      };

    case "WEB_TOGGLE_DONE":
      return {
        ...state,
        web: { ...state.web, busy: false },
      };

    case "WEB_TOGGLE_ERROR":
      return {
        ...state,
        web: { busy: false, error: action.error },
      };

    case "EXIT_FETCHED":
      return {
        ...state,
        exit: applyExitData(state.exit, action.data),
      };

    case "EXIT_POST_START":
      return {
        ...state,
        exit: {
          ...state.exit,
          busy: true,
          actionError: "",
        },
      };

    case "EXIT_POST_SUCCESS":
      return {
        ...state,
        exit: applyExitData(state.exit, action.data, {
          busy: false,
          actionError: "",
        }),
      };

    case "EXIT_POST_ERROR":
      return {
        ...state,
        exit: {
          ...state.exit,
          busy: false,
          actionError: action.error,
        },
      };

    case "EXIT_POST_FINALLY":
      return {
        ...state,
        exit: {
          ...state.exit,
          busy: false,
        },
      };

    case "EXIT_SELECT_DRAFT":
      return {
        ...state,
        exit: {
          ...state.exit,
          draftNode: action.node,
        },
      };

    case "REWRITE_START":
      return {
        ...state,
        rewrite: { busy: true, error: "" },
      };

    case "REWRITE_DONE":
      return {
        ...state,
        rewrite: { ...state.rewrite, busy: false },
      };

    case "REWRITE_ERROR":
      return {
        ...state,
        rewrite: { busy: false, error: action.error },
      };

    case "PROMPT_LOADED":
      return {
        ...state,
        prompt: {
          active: action.prompt,
          busy: false,
          error: "",
        },
      };

    case "PROMPT_DISMISS":
      return {
        ...state,
        prompt: {
          active: null,
          busy: false,
          error: "",
        },
      };

    case "PROMPT_CHOICE_START":
      return {
        ...state,
        prompt: {
          ...state.prompt,
          busy: true,
          error: "",
        },
      };

    case "PROMPT_CHOICE_ERROR":
      return {
        ...state,
        prompt: {
          ...state.prompt,
          busy: false,
          error: action.error,
        },
      };

    case "LOGS_OPEN":
      return {
        ...state,
        logs: {
          ...state.logs,
          lines: [],
          streamState: "live",
        },
      };

    case "LOGS_LINE":
      return {
        ...state,
        logs: {
          ...state.logs,
          lines: [...state.logs.lines, action.line],
        },
      };

    case "LOGS_ERROR":
      return {
        ...state,
        logs: {
          ...state.logs,
          streamState: "reconnecting",
        },
      };

    case "LOGS_CLEAR":
      return {
        ...state,
        logs: {
          ...state.logs,
          lines: [],
        },
      };

    case "LOGS_TOGGLE_AUTOSCROLL":
      return {
        ...state,
        logs: {
          ...state.logs,
          autoScroll: !state.logs.autoScroll,
        },
      };
  }
}
