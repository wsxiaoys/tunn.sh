import { useCallback, useEffect, useReducer, useRef } from "react";
import {
  ApiHttpError,
  fetchExit,
  fetchNodeConfig,
  fetchPingCache,
  fetchRewritePrompt,
  fetchStatus,
  openLogs,
  postDeviceAction,
  postExit,
  postNodeAction,
  postNodeConfig,
  postPing,
  postRewrite,
  postWeb,
  type ExitUpdateReq,
  type NodeConfigUpdateReq,
  type RewriteReq,
} from "./api";
import type { PanelTab } from "./components/Topbar";
import { initialState, normalizePingKey, reducer, type AppState } from "./store";
import {
  STATUS_POLL_MS,
  clearPromptQueryParam,
  errorMessage,
  isSafeTunnHTTPURL,
} from "./utils";

export interface PanelController {
  state: AppState;
  refreshAll: () => void;
  toggleWeb: () => Promise<void>;
  updateRewrite: (payload: RewriteReq) => Promise<boolean>;
  selectExitDraft: (node: string) => void;
  toggleExit: () => Promise<void>;
  changeExitNode: (node: string) => Promise<void>;
  pingNode: (target: string) => Promise<void>;
  choosePrompt: (enabled: boolean) => Promise<void>;
  dismissPrompt: () => void;
  toggleAutoScroll: () => void;
  clearLogs: () => void;
  toggleNodeAutoScroll: () => void;
  clearNodeLogs: () => void;
  startNode: () => Promise<void>;
  stopNode: () => Promise<void>;
  reloadNode: () => Promise<void>;
  updateNodeConfig: (payload: NodeConfigUpdateReq) => Promise<boolean>;
  startDevice: () => Promise<void>;
  stopDevice: () => Promise<void>;
}

export function usePanelController(activeTab: PanelTab = "topology"): PanelController {
  const [state, dispatch] = useReducer(reducer, initialState);
  const stateRef = useRef(state);
  stateRef.current = state;

  const loadStatus = useCallback(async () => {
    try {
      const data = await fetchStatus();
      dispatch({ type: "STATUS_LOADED", data });
    } catch {
      dispatch({ type: "STATUS_ERROR" });
    }
  }, []);

  const loadExit = useCallback(async (force = false) => {
    try {
      const ex = await fetchExit(force);
      dispatch({ type: "EXIT_FETCHED", data: ex });
    } catch {
      // Ignore transient poll errors; status indicator covers disconnects.
    }
  }, []);

  const loadPingCache = useCallback(async () => {
    try {
      const results = await fetchPingCache();
      dispatch({ type: "PING_CACHE_LOADED", results });
    } catch {
      // Best-effort cache hydration.
    }
  }, []);

  const loadNodeConfig = useCallback(async () => {
    try {
      const cfg = await fetchNodeConfig();
      dispatch({ type: "NODE_CONFIG_LOADED", data: cfg });
    } catch {
      // Ignore 404 or transient errors when talking to older backends/mocks.
    }
  }, []);

  const refreshAll = useCallback(() => {
    void loadStatus();
    void loadExit(true);
    void loadPingCache();
    void loadNodeConfig();
  }, [loadStatus, loadExit, loadPingCache, loadNodeConfig]);

  const toggleWeb = useCallback(async () => {
    const cur = stateRef.current;
    if (cur.web.busy || !cur.status) return;
    const nextEnabled = !Boolean(cur.status.device?.web_enabled);
    dispatch({ type: "WEB_TOGGLE_START" });
    try {
      await postWeb(nextEnabled);
      await loadStatus();
      dispatch({ type: "WEB_TOGGLE_DONE" });
    } catch (err) {
      dispatch({
        type: "WEB_TOGGLE_ERROR",
        error: `Failed to toggle proxy: ${errorMessage(err)}`,
      });
    }
  }, [loadStatus]);

  const updateRewrite = useCallback(
    async (payload: RewriteReq): Promise<boolean> => {
      if (stateRef.current.rewrite.busy) return false;
      dispatch({ type: "REWRITE_START" });
      try {
        await postRewrite(payload);
        await loadStatus();
        dispatch({ type: "REWRITE_DONE" });
        return true;
      } catch (err) {
        dispatch({
          type: "REWRITE_ERROR",
          error: `Failed to update rewrite rule: ${errorMessage(err)}`,
        });
        return false;
      }
    },
    [loadStatus],
  );

  const submitExit = useCallback(
    async (payload: ExitUpdateReq) => {
      if (stateRef.current.exit.busy) return;
      dispatch({ type: "EXIT_POST_START" });
      try {
        const body = await postExit(payload);
        dispatch({ type: "EXIT_POST_SUCCESS", data: body });
      } catch (err) {
        dispatch({
          type: "EXIT_POST_ERROR",
          error: `Failed to update exit proxy: ${errorMessage(err)}`,
        });
      } finally {
        dispatch({ type: "EXIT_POST_FINALLY" });
        await loadStatus();
      }
    },
    [loadStatus],
  );

  const selectExitDraft = useCallback((node: string) => {
    dispatch({ type: "EXIT_SELECT_DRAFT", node });
  }, []);

  const toggleExit = useCallback(async () => {
    const cur = stateRef.current.exit;
    const enabled = Boolean(cur.data?.enabled);
    if (enabled) {
      await submitExit({ enabled: false });
    } else {
      const node = cur.draftNode;
      if (!node) return;
      await submitExit({ enabled: true, node });
    }
  }, [submitExit]);

  const changeExitNode = useCallback(
    async (node: string) => {
      dispatch({ type: "EXIT_SELECT_DRAFT", node });
      const enabled = Boolean(stateRef.current.exit.data?.enabled);
      if (enabled && node) {
        await submitExit({ enabled: true, node });
      }
    },
    [submitExit],
  );

  const pingNode = useCallback(async (target: string) => {
    const key = normalizePingKey(target);
    if (!key || stateRef.current.ping.busyTargets[key]) return;
    dispatch({ type: "PING_START", target: key });
    try {
      const result = await postPing(key);
      dispatch({ type: "PING_SUCCESS", target: key, result });
    } catch (err) {
      dispatch({
        type: "PING_ERROR",
        target: key,
        error: `Ping failed: ${errorMessage(err)}`,
      });
    }
  }, []);

  const choosePrompt = useCallback(
    async (enabled: boolean) => {
      const active = stateRef.current.prompt.active;
      if (!active || stateRef.current.prompt.busy) return;
      dispatch({ type: "PROMPT_CHOICE_START" });
      try {
        await postRewrite({ origin: active.origin, enabled });
        const target = active.url;
        clearPromptQueryParam();
        if (isSafeTunnHTTPURL(target)) {
          window.location.href = target;
          return;
        }
        dispatch({ type: "PROMPT_DISMISS" });
        await loadStatus();
      } catch (err) {
        dispatch({
          type: "PROMPT_CHOICE_ERROR",
          error: `Failed to save preference: ${errorMessage(err)}`,
        });
      }
    },
    [loadStatus],
  );

  const dismissPrompt = useCallback(() => {
    dispatch({ type: "PROMPT_DISMISS" });
    clearPromptQueryParam();
  }, []);

  const toggleAutoScroll = useCallback(() => {
    dispatch({ type: "LOGS_TOGGLE_AUTOSCROLL" });
  }, []);

  const clearLogs = useCallback(() => {
    dispatch({ type: "LOGS_CLEAR" });
  }, []);

  const toggleNodeAutoScroll = useCallback(() => {
    dispatch({ type: "NODE_LOGS_TOGGLE_AUTOSCROLL" });
  }, []);

  const clearNodeLogs = useCallback(() => {
    dispatch({ type: "NODE_LOGS_CLEAR" });
  }, []);

  const runNodeAction = useCallback(
    async (action: "start" | "stop" | "reload") => {
      if (stateRef.current.nodeAction.busy) return;
      dispatch({ type: "NODE_ACTION_START" });
      try {
        await postNodeAction(action);
        await Promise.all([loadStatus(), loadNodeConfig()]);
        dispatch({ type: "NODE_ACTION_DONE" });
      } catch (err) {
        dispatch({
          type: "NODE_ACTION_ERROR",
          error: `Failed to ${action} node: ${errorMessage(err)}`,
        });
      }
    },
    [loadStatus, loadNodeConfig],
  );

  const startNode = useCallback(() => runNodeAction("start"), [runNodeAction]);
  const stopNode = useCallback(() => runNodeAction("stop"), [runNodeAction]);
  const reloadNode = useCallback(() => runNodeAction("reload"), [runNodeAction]);

  const updateNodeConfig = useCallback(
    async (payload: NodeConfigUpdateReq): Promise<boolean> => {
      if (stateRef.current.nodeConfig.busy) return false;
      dispatch({ type: "NODE_CONFIG_SAVE_START" });
      try {
        const updated = await postNodeConfig(payload);
        dispatch({ type: "NODE_CONFIG_SAVE_SUCCESS", data: updated });
        void loadStatus();
        return true;
      } catch (err) {
        dispatch({
          type: "NODE_CONFIG_SAVE_ERROR",
          error: `Failed to save node settings: ${errorMessage(err)}`,
        });
        return false;
      }
    },
    [loadStatus],
  );

  const runDeviceAction = useCallback(
    async (action: "start" | "stop") => {
      if (stateRef.current.deviceAction.busy) return;
      dispatch({ type: "DEVICE_ACTION_START" });
      try {
        await postDeviceAction(action);
        await Promise.all([loadStatus(), loadExit(true)]);
        dispatch({ type: "DEVICE_ACTION_DONE" });
      } catch (err) {
        dispatch({
          type: "DEVICE_ACTION_ERROR",
          error: `Failed to ${action} device: ${errorMessage(err)}`,
        });
      }
    },
    [loadStatus, loadExit],
  );

  const startDevice = useCallback(() => runDeviceAction("start"), [runDeviceAction]);
  const stopDevice = useCallback(() => runDeviceAction("stop"), [runDeviceAction]);

  useEffect(() => {
    // Load rewrite prompt if ?rewrite_prompt=<id> is present.
    const params = new URLSearchParams(window.location.search);
    const id = (params.get("rewrite_prompt") || "").trim();
    if (id) {
      void (async () => {
        try {
          const prompt = await fetchRewritePrompt(id);
          if (!prompt || !prompt.origin || !isSafeTunnHTTPURL(prompt.url)) {
            clearPromptQueryParam();
            return;
          }
          dispatch({ type: "PROMPT_LOADED", prompt });
        } catch (err) {
          if (err instanceof ApiHttpError) {
            clearPromptQueryParam();
          }
          // Ignore transient network errors.
        }
      })();
    }

    void loadStatus();
    void loadExit(false);
    void loadPingCache();
    void loadNodeConfig();
    const timer = window.setInterval(() => {
      void loadStatus();
    }, STATUS_POLL_MS);

    return () => {
      window.clearInterval(timer);
    };
  }, [loadStatus, loadExit, loadPingCache, loadNodeConfig]);

  useEffect(() => {
    if (activeTab === "device") {
      return openLogs({
        source: "device",
        onOpen: () => dispatch({ type: "LOGS_OPEN" }),
        onLine: (line) => dispatch({ type: "LOGS_LINE", line }),
        onError: () => dispatch({ type: "LOGS_ERROR" }),
      });
    }
    if (activeTab === "node") {
      return openLogs({
        source: "node",
        onOpen: () => dispatch({ type: "NODE_LOGS_OPEN" }),
        onLine: (line) => dispatch({ type: "NODE_LOGS_LINE", line }),
        onError: () => dispatch({ type: "NODE_LOGS_ERROR" }),
      });
    }
    return undefined;
  }, [activeTab]);

  return {
    state,
    refreshAll,
    toggleWeb,
    updateRewrite,
    selectExitDraft,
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
  };
}
