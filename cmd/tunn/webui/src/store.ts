import type {
  ExitStatus,
  NodeConfig,
  PingResult,
  RewritePrompt,
  StatusReport,
} from "./api";

export type ConnectionState = "connecting" | "ok" | "error";
export type StreamState = "connecting" | "live" | "reconnecting";

export interface LogStreamSlice {
  lines: string[];
  streamState: StreamState;
  autoScroll: boolean;
}

export interface AppState {
  connection: ConnectionState;
  status: StatusReport | null;
  nodeConfig: {
    data: NodeConfig | null;
    busy: boolean;
    error: string;
    saved: boolean;
  };
  nodeAction: {
    busy: boolean;
    error: string;
  };
  deviceAction: {
    busy: boolean;
    error: string;
  };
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
  ping: {
    results: Record<string, PingResult>;
    busyTargets: Record<string, boolean>;
    errors: Record<string, string>;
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
  logs: LogStreamSlice;
  nodeLogs: LogStreamSlice;
}

export const initialState: AppState = {
  connection: "connecting",
  status: null,
  nodeConfig: {
    data: null,
    busy: false,
    error: "",
    saved: false,
  },
  nodeAction: {
    busy: false,
    error: "",
  },
  deviceAction: {
    busy: false,
    error: "",
  },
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
  ping: {
    results: {},
    busyTargets: {},
    errors: {},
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
  nodeLogs: {
    lines: [],
    streamState: "connecting",
    autoScroll: true,
  },
};

export type Action =
  | { type: "STATUS_LOADED"; data: StatusReport }
  | { type: "STATUS_ERROR" }
  | { type: "NODE_CONFIG_LOADED"; data: NodeConfig }
  | { type: "NODE_CONFIG_SAVE_START" }
  | { type: "NODE_CONFIG_SAVE_SUCCESS"; data: NodeConfig }
  | { type: "NODE_CONFIG_SAVE_ERROR"; error: string }
  | { type: "NODE_ACTION_START" }
  | { type: "NODE_ACTION_DONE" }
  | { type: "NODE_ACTION_ERROR"; error: string }
  | { type: "DEVICE_ACTION_START" }
  | { type: "DEVICE_ACTION_DONE" }
  | { type: "DEVICE_ACTION_ERROR"; error: string }
  | { type: "WEB_TOGGLE_START" }
  | { type: "WEB_TOGGLE_DONE" }
  | { type: "WEB_TOGGLE_ERROR"; error: string }
  | { type: "EXIT_FETCHED"; data: ExitStatus }
  | { type: "EXIT_POST_START" }
  | { type: "EXIT_POST_SUCCESS"; data: ExitStatus }
  | { type: "EXIT_POST_ERROR"; error: string }
  | { type: "EXIT_POST_FINALLY" }
  | { type: "EXIT_SELECT_DRAFT"; node: string }
  | { type: "PING_CACHE_LOADED"; results: Record<string, PingResult> }
  | { type: "PING_START"; target: string }
  | { type: "PING_SUCCESS"; target: string; result: PingResult }
  | { type: "PING_ERROR"; target: string; error: string }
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
  | { type: "LOGS_TOGGLE_AUTOSCROLL" }
  | { type: "NODE_LOGS_OPEN" }
  | { type: "NODE_LOGS_LINE"; line: string }
  | { type: "NODE_LOGS_ERROR" }
  | { type: "NODE_LOGS_CLEAR" }
  | { type: "NODE_LOGS_TOGGLE_AUTOSCROLL" };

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
    relayNodes.map((n) => [n.name, n.status || "", n.nat || ""]),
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

export function normalizePingKey(target: string): string {
  return target.trim().replace(/\.tunn$/i, "").toLowerCase();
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

    case "NODE_CONFIG_LOADED":
      return {
        ...state,
        nodeConfig: {
          ...state.nodeConfig,
          data: action.data,
        },
      };

    case "NODE_CONFIG_SAVE_START":
      return {
        ...state,
        nodeConfig: {
          ...state.nodeConfig,
          busy: true,
          error: "",
          saved: false,
        },
      };

    case "NODE_CONFIG_SAVE_SUCCESS":
      return {
        ...state,
        nodeConfig: {
          data: action.data,
          busy: false,
          error: "",
          saved: true,
        },
      };

    case "NODE_CONFIG_SAVE_ERROR":
      return {
        ...state,
        nodeConfig: {
          ...state.nodeConfig,
          busy: false,
          error: action.error,
          saved: false,
        },
      };

    case "NODE_ACTION_START":
      return {
        ...state,
        nodeAction: { busy: true, error: "" },
      };

    case "NODE_ACTION_DONE":
      return {
        ...state,
        nodeAction: { busy: false, error: "" },
      };

    case "NODE_ACTION_ERROR":
      return {
        ...state,
        nodeAction: { busy: false, error: action.error },
      };

    case "DEVICE_ACTION_START":
      return {
        ...state,
        deviceAction: { busy: true, error: "" },
      };

    case "DEVICE_ACTION_DONE":
      return {
        ...state,
        deviceAction: { busy: false, error: "" },
      };

    case "DEVICE_ACTION_ERROR":
      return {
        ...state,
        deviceAction: { busy: false, error: action.error },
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

    case "PING_CACHE_LOADED": {
      const merged: Record<string, PingResult> = { ...state.ping.results };
      for (const [k, v] of Object.entries(action.results)) {
        merged[normalizePingKey(k)] = v;
      }
      return {
        ...state,
        ping: {
          ...state.ping,
          results: merged,
        },
      };
    }

    case "PING_START": {
      const key = normalizePingKey(action.target);
      const nextErrors = { ...state.ping.errors };
      delete nextErrors[key];
      return {
        ...state,
        ping: {
          ...state.ping,
          busyTargets: { ...state.ping.busyTargets, [key]: true },
          errors: nextErrors,
        },
      };
    }

    case "PING_SUCCESS": {
      const key = normalizePingKey(action.target);
      const nextBusy = { ...state.ping.busyTargets };
      delete nextBusy[key];
      const nextErrors = { ...state.ping.errors };
      delete nextErrors[key];
      return {
        ...state,
        ping: {
          results: { ...state.ping.results, [key]: action.result },
          busyTargets: nextBusy,
          errors: nextErrors,
        },
      };
    }

    case "PING_ERROR": {
      const key = normalizePingKey(action.target);
      const nextBusy = { ...state.ping.busyTargets };
      delete nextBusy[key];
      return {
        ...state,
        ping: {
          ...state.ping,
          busyTargets: nextBusy,
          errors: { ...state.ping.errors, [key]: action.error },
        },
      };
    }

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

    case "NODE_LOGS_OPEN":
      return {
        ...state,
        nodeLogs: {
          ...state.nodeLogs,
          lines: [],
          streamState: "live",
        },
      };

    case "NODE_LOGS_LINE":
      return {
        ...state,
        nodeLogs: {
          ...state.nodeLogs,
          lines: [...state.nodeLogs.lines, action.line],
        },
      };

    case "NODE_LOGS_ERROR":
      return {
        ...state,
        nodeLogs: {
          ...state.nodeLogs,
          streamState: "reconnecting",
        },
      };

    case "NODE_LOGS_CLEAR":
      return {
        ...state,
        nodeLogs: {
          ...state.nodeLogs,
          lines: [],
        },
      };

    case "NODE_LOGS_TOGGLE_AUTOSCROLL":
      return {
        ...state,
        nodeLogs: {
          ...state.nodeLogs,
          autoScroll: !state.nodeLogs.autoScroll,
        },
      };
  }
}
