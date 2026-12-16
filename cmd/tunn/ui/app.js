(() => {
  const $ = (id) => document.getElementById(id);

  const connDot = $("conn-dot");
  const listenMeta = $("listen-meta");
  const refreshBtn = $("refresh-status");

  const webToggle = $("web-toggle");
  const webToggleLabel = $("web-toggle-label");
  const kvListen = $("kv-listen");
  const copyListenBtn = $("copy-listen");
  const kvPAC = $("kv-pac");
  const copyPACBtn = $("copy-pac");
  const kvPACState = $("kv-pac-state");
  const webError = $("web-error");
  const rulesBox = $("rules-box");
  const rulesReason = $("rules-reason");
  const rulesPre = $("rules-pre");
  const copyRulesBtn = $("copy-rules");

  const rewritePromptBanner = $("rewrite-prompt");
  const promptStatusEl = $("prompt-status");
  const promptOriginEl = $("prompt-origin");
  const promptSnippetEl = $("prompt-snippet");
  const promptEnableBtn = $("prompt-enable");
  const promptKeepBtn = $("prompt-keep");
  const promptDismissBtn = $("prompt-dismiss");
  const promptErrorEl = $("prompt-error");

  const rewriteDefaultToggle = $("rewrite-default-toggle");
  const rewriteDefaultLabel = $("rewrite-default-label");
  const rewriteListEl = $("rewrite-list");
  const rewriteAddForm = $("rewrite-add-form");
  const rewriteAddInput = $("rewrite-add-input");
  const rewriteAddBtn = $("rewrite-add-btn");
  const rewriteErrorEl = $("rewrite-error");

  const exitToggle = $("exit-toggle");
  const exitToggleLabel = $("exit-toggle-label");
  const exitNodeSelect = $("exit-node-select");
  const exitStatusPill = $("exit-status-pill");
  const exitStatusDetail = $("exit-status-detail");
  const kvExitSocks5 = $("kv-exit-socks5");
  const copyExitSocks5Btn = $("copy-exit-socks5");
  const kvExitHttp = $("kv-exit-http");
  const copyExitHttpBtn = $("copy-exit-http");
  const exitErrorEl = $("exit-error");

  const stDevBadge = $("st-dev-badge");
  const stDevWeb = $("st-dev-web");
  const stDevMode = $("st-dev-mode");
  const stDevUnitRow = $("st-dev-unit-row");
  const stDevUnit = $("st-dev-unit");
  const copyDevUnitBtn = $("copy-dev-unit");
  const stDevRelay = $("st-dev-relay");
  const stDevLog = $("st-dev-log");
  const copyDevLogBtn = $("copy-dev-log");

  const stNodeBadge = $("st-node-badge");
  const stNodePid = $("st-node-pid");
  const stNodeName = $("st-node-name");
  const stNodeRoom = $("st-node-room");
  const stNodeRelay = $("st-node-relay");
  const stNodeTransport = $("st-node-transport");
  const stNodeMode = $("st-node-mode");
  const stNodeUnitRow = $("st-node-unit-row");
  const stNodeUnit = $("st-node-unit");
  const copyNodeUnitBtn = $("copy-node-unit");
  const stNodeLog = $("st-node-log");
  const copyNodeLogBtn = $("copy-node-log");

  const logOutput = $("log-output");
  const logStreamState = $("log-stream-state");
  const logStreamText = $("log-stream-text");
  const logAutoscrollBtn = $("log-autoscroll");
  const logCopyBtn = $("log-copy");
  const logClearBtn = $("log-clear");

  const MAX_VISIBLE_INTERFACES = 5;
  const COPY_FEEDBACK_MS = 1400;

  let webEnabled = false;
  let busy = false;
  let exitEnabled = false;
  let exitBusy = false;
  let exitActionError = "";
  let exitSelectedDraft = "";
  let lastExitNodesSignature = "";
  let rewriteBusy = false;
  let rewriteDefault = false;
  let lastRewriteSignature = "";
  let activePrompt = null;
  let autoScroll = true;
  let pacExpanded = false;
  let lastPACSignature = "";
  let lastDev = null;

  const copyTimers = new WeakMap();

  function shortenHomePath(p) {
    if (!p) return "";
    return p.replace(/^\/(?:Users|home)\/[^/]+\//, "~/");
  }

  function capitalize(s) {
    if (!s) return "";
    return s.charAt(0).toUpperCase() + s.slice(1);
  }

  async function writeClipboard(text) {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      await navigator.clipboard.writeText(text);
      return;
    }
    const ta = document.createElement("textarea");
    ta.value = text;
    ta.setAttribute("readonly", "");
    ta.style.position = "fixed";
    ta.style.opacity = "0";
    document.body.appendChild(ta);
    ta.select();
    const ok = document.execCommand("copy");
    document.body.removeChild(ta);
    if (!ok) throw new Error("clipboard unavailable");
  }

  function flashButton(btn, tempLabel, restoreLabel) {
    const prev = copyTimers.get(btn);
    if (prev) clearTimeout(prev);
    btn.textContent = tempLabel;
    btn.classList.add("is-copied");
    const timer = setTimeout(() => {
      btn.textContent = restoreLabel;
      btn.classList.remove("is-copied");
      copyTimers.delete(btn);
    }, COPY_FEEDBACK_MS);
    copyTimers.set(btn, timer);
  }

  function wireCopyButton(btn, getText, defaultLabel = "Copy") {
    btn.addEventListener("click", async () => {
      const value = getText();
      if (!value) return;
      try {
        await writeClipboard(value);
        flashButton(btn, "Copied", defaultLabel);
      } catch {
        flashButton(btn, "Failed", defaultLabel);
      }
    });
  }

  function setCopyField(textEl, btnEl, rawValue, displayValue) {
    if (rawValue) {
      textEl.textContent = displayValue ?? rawValue;
      textEl.title = rawValue;
      btnEl.dataset.copyValue = rawValue;
      btnEl.hidden = false;
    } else {
      textEl.textContent = "—";
      textEl.removeAttribute("title");
      btnEl.dataset.copyValue = "";
      btnEl.hidden = true;
    }
  }

  function setMonoValue(el, value) {
    if (value) {
      el.textContent = value;
      el.title = value;
    } else {
      el.textContent = "—";
      el.removeAttribute("title");
    }
  }

  function setPill(el, label, variant) {
    el.textContent = label;
    el.className = `pill pill-${variant}`;
  }

  function setServiceField(modeEl, unitRowEl, unitEl, copyBtn, mode, unitPath) {
    modeEl.textContent = mode || "none";
    if (unitPath) {
      unitRowEl.hidden = false;
      unitEl.textContent = shortenHomePath(unitPath);
      unitEl.title = unitPath;
      copyBtn.dataset.copyValue = unitPath;
    } else {
      unitRowEl.hidden = true;
      unitEl.textContent = "";
      unitEl.removeAttribute("title");
      copyBtn.dataset.copyValue = "";
    }
  }

  function setError(msg) {
    if (!msg) {
      webError.hidden = true;
      webError.textContent = "";
      return;
    }
    webError.hidden = false;
    webError.textContent = msg;
  }

  function setRewriteError(msg) {
    if (!msg) {
      rewriteErrorEl.hidden = true;
      rewriteErrorEl.textContent = "";
      return;
    }
    rewriteErrorEl.hidden = false;
    rewriteErrorEl.textContent = msg;
  }

  function setPromptError(msg) {
    if (!msg) {
      promptErrorEl.hidden = true;
      promptErrorEl.textContent = "";
      return;
    }
    promptErrorEl.hidden = false;
    promptErrorEl.textContent = msg;
  }

  function setExitError(msg) {
    if (!msg) {
      exitErrorEl.hidden = true;
      exitErrorEl.textContent = "";
      return;
    }
    exitErrorEl.hidden = false;
    exitErrorEl.textContent = msg;
  }

  function exitStatusVariant(status) {
    switch (status) {
      case "direct":
      case "direct-wan":
      case "peer-relay":
        return "ok";
      case "UDP blocked":
        return "warn";
      default:
        return "muted";
    }
  }

  function formatExitNodeOption(n) {
    const parts = [];
    parts.push(n.online ? "online" : "offline");
    if (n.nat && n.nat.toLowerCase() === "symmetric") {
      parts.push("symmetric NAT");
    }
    return `${n.name} (${parts.join(", ")})`;
  }

  function renderExitSection(ex) {
    if (!ex || typeof ex !== "object") return;
    exitEnabled = Boolean(ex.enabled);

    const relayNodes = Array.isArray(ex.nodes)
      ? ex.nodes.filter((n) => n && n.relay && n.name)
      : [];

    const nodesSig = JSON.stringify(relayNodes.map((n) => [n.name, Boolean(n.online), n.nat || ""]));
    if (nodesSig !== lastExitNodesSignature) {
      lastExitNodesSignature = nodesSig;
      const prevVal = exitNodeSelect.value || exitSelectedDraft;
      exitNodeSelect.textContent = "";
      if (relayNodes.length === 0) {
        const opt = document.createElement("option");
        opt.value = "";
        opt.textContent = "No relay-capable nodes in this room";
        exitNodeSelect.appendChild(opt);
      } else {
        for (const n of relayNodes) {
          const opt = document.createElement("option");
          opt.value = n.name;
          opt.textContent = formatExitNodeOption(n);
          exitNodeSelect.appendChild(opt);
        }
        if (ex.selected_node && relayNodes.some((n) => n.name === ex.selected_node)) {
          exitNodeSelect.value = ex.selected_node;
        } else if (prevVal && relayNodes.some((n) => n.name === prevVal)) {
          exitNodeSelect.value = prevVal;
        } else {
          exitNodeSelect.value = relayNodes[0].name;
        }
        exitSelectedDraft = exitNodeSelect.value;
      }
    } else if (ex.selected_node && relayNodes.some((n) => n.name === ex.selected_node) && !exitBusy) {
      exitNodeSelect.value = ex.selected_node;
      exitSelectedDraft = ex.selected_node;
    }

    const hasNodes = relayNodes.length > 0;
    exitNodeSelect.disabled = exitBusy || !hasNodes;
    exitToggle.disabled = exitBusy || (!exitEnabled && !hasNodes);
    exitToggle.setAttribute("aria-checked", String(exitEnabled));
    exitToggleLabel.textContent = exitEnabled ? "ON" : "OFF";

    const st = ex.status || "idle";
    setPill(exitStatusPill, st, exitStatusVariant(st));
    const detailParts = [];
    if (ex.selected_node) {
      detailParts.push(ex.selected_node);
    }
    if (ex.last_error) {
      detailParts.push(ex.last_error);
    }
    exitStatusDetail.textContent = detailParts.join(" · ");
    exitStatusDetail.title = detailParts.join(" · ");

    const socksURL = ex.socks5_url || "socks5h://127.0.0.1:22880";
    const httpURL = ex.http_url || "http://127.0.0.1:22880";
    setCopyField(kvExitSocks5, copyExitSocks5Btn, socksURL);
    setCopyField(kvExitHttp, copyExitHttpBtn, httpURL);

    if (ex.nodes_fetch_error) {
      setExitError(`Room node discovery failed: ${ex.nodes_fetch_error}`);
    } else if (exitActionError) {
      setExitError(exitActionError);
    } else if (!exitBusy) {
      setExitError("");
    }
  }

  async function fetchExit(forceRefresh = false) {
    try {
      const url = forceRefresh ? "/v1/exit?refresh=1" : "/v1/exit";
      const res = await fetch(url, { cache: "no-store" });
      if (!res.ok) return;
      const ex = await res.json();
      renderExitSection(ex);
    } catch {
      // Ignore transient poll errors; status indicator covers disconnects.
    }
  }

  async function postExit(payload) {
    if (exitBusy) return;
    exitBusy = true;
    exitToggle.disabled = true;
    exitNodeSelect.disabled = true;
    exitActionError = "";
    setExitError("");
    try {
      const res = await fetch("/v1/exit", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
      const body = await res.json().catch(() => ({}));
      if (!res.ok) {
        throw new Error(body.error || `HTTP ${res.status}`);
      }
      renderExitSection(body);
    } catch (err) {
      exitActionError = `Failed to update exit proxy: ${err.message}`;
      setExitError(exitActionError);
    } finally {
      exitBusy = false;
      await fetchStatus();
    }
  }

  function isSafeTunnHTTPURL(raw) {
    try {
      const u = new URL(raw);
      return u.protocol === "http:" && u.hostname.toLowerCase().endsWith(".tunn") && !u.username && !u.password;
    } catch {
      return false;
    }
  }

  function clearPromptQueryParam() {
    const url = new URL(window.location.href);
    if (url.searchParams.has("rewrite_prompt")) {
      url.searchParams.delete("rewrite_prompt");
      window.history.replaceState({}, "", url.pathname + url.search + url.hash);
    }
  }

  async function postRewrite(payload) {
    const res = await fetch("/v1/web/rewrite", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload),
    });
    const body = await res.json().catch(() => ({}));
    if (!res.ok) {
      throw new Error(body.error || `HTTP ${res.status}`);
    }
    return body;
  }

  function renderRewriteSection(dev) {
    const rules = (dev && dev.rewrite && typeof dev.rewrite === "object") ? dev.rewrite : {};
    const recents = Array.isArray(dev && dev.recent_origins) ? dev.recent_origins : [];
    rewriteDefault = Boolean(rules["*"]);

    rewriteDefaultToggle.disabled = rewriteBusy;
    rewriteDefaultToggle.setAttribute("aria-checked", String(rewriteDefault));
    rewriteDefaultLabel.textContent = rewriteDefault ? "ON" : "OFF";

    const sig = JSON.stringify({ rules, recents, rewriteBusy });
    if (sig === lastRewriteSignature) return;
    lastRewriteSignature = sig;

    const seen = new Set();
    const rows = [];
    for (const ro of recents) {
      if (!ro || !ro.origin || seen.has(ro.origin)) continue;
      seen.add(ro.origin);
      const hasOverride = Object.prototype.hasOwnProperty.call(rules, ro.origin);
      rows.push({
        origin: ro.origin,
        lastStatus: ro.last_status || 0,
        explicit: hasOverride,
        enabled: hasOverride ? Boolean(rules[ro.origin]) : rewriteDefault,
      });
    }
    const extraOrigins = Object.keys(rules)
      .filter((k) => k !== "*" && !seen.has(k))
      .sort();
    for (const origin of extraOrigins) {
      rows.push({
        origin,
        lastStatus: 0,
        explicit: true,
        enabled: Boolean(rules[origin]),
      });
    }

    rewriteListEl.textContent = "";
    if (rows.length === 0) {
      rewriteListEl.hidden = true;
      return;
    }
    rewriteListEl.hidden = false;

    for (const row of rows) {
      const el = document.createElement("div");
      el.className = "rewrite-row";

      const info = document.createElement("div");
      info.className = "rewrite-row-info";

      const name = document.createElement("span");
      name.className = "rewrite-origin";
      name.textContent = row.origin;
      name.title = row.origin;
      info.appendChild(name);

      if (row.lastStatus === 400 || row.lastStatus === 403 || row.lastStatus === 421) {
        info.appendChild(makePill(`HTTP ${row.lastStatus}`, "warn"));
      }
      if (row.explicit) {
        const tag = document.createElement("span");
        tag.className = "mode-badge";
        tag.textContent = "override";
        info.appendChild(tag);
      }

      const actions = document.createElement("div");
      actions.className = "rewrite-row-actions";

      if (row.explicit) {
        const resetBtn = document.createElement("button");
        resetBtn.type = "button";
        resetBtn.className = "btn btn-sm";
        resetBtn.textContent = "Reset";
        resetBtn.disabled = rewriteBusy;
        resetBtn.addEventListener("click", () => updateRewrite({ origin: row.origin, remove: true }));
        actions.appendChild(resetBtn);
      }

      const sw = document.createElement("button");
      sw.type = "button";
      sw.className = "switch switch-sm";
      sw.setAttribute("role", "switch");
      sw.setAttribute("aria-checked", String(row.enabled));
      sw.setAttribute("aria-label", `Rewrite Host for ${row.origin}`);
      sw.disabled = rewriteBusy;

      const track = document.createElement("span");
      track.className = "switch-track";
      const thumb = document.createElement("span");
      thumb.className = "switch-thumb";
      track.appendChild(thumb);
      sw.appendChild(track);

      const lbl = document.createElement("span");
      lbl.className = "switch-label";
      lbl.textContent = row.enabled ? "ON" : "OFF";
      sw.appendChild(lbl);

      sw.addEventListener("click", () => updateRewrite({ origin: row.origin, enabled: !row.enabled }));
      actions.appendChild(sw);

      el.appendChild(info);
      el.appendChild(actions);
      rewriteListEl.appendChild(el);
    }
  }

  async function updateRewrite(payload) {
    if (rewriteBusy) return false;
    rewriteBusy = true;
    rewriteDefaultToggle.disabled = true;
    rewriteAddBtn.disabled = true;
    if (lastDev) renderRewriteSection(lastDev);
    setRewriteError("");
    let ok = false;
    try {
      await postRewrite(payload);
      lastRewriteSignature = "";
      await fetchStatus();
      ok = true;
    } catch (err) {
      setRewriteError(`Failed to update rewrite rule: ${err.message}`);
    } finally {
      rewriteBusy = false;
      rewriteDefaultToggle.disabled = false;
      rewriteAddBtn.disabled = false;
      if (lastDev) renderRewriteSection(lastDev);
    }
    return ok;
  }

  async function loadRewritePrompt() {
    const params = new URLSearchParams(window.location.search);
    const id = (params.get("rewrite_prompt") || "").trim();
    if (!id) return;
    try {
      const res = await fetch(`/v1/web/rewrite-prompt?id=${encodeURIComponent(id)}`, { cache: "no-store" });
      if (!res.ok) {
        clearPromptQueryParam();
        return;
      }
      const prompt = await res.json();
      if (!prompt || !prompt.origin || !isSafeTunnHTTPURL(prompt.url)) {
        clearPromptQueryParam();
        return;
      }
      activePrompt = prompt;
      promptStatusEl.textContent = `HTTP ${prompt.status || 403}`;
      promptOriginEl.textContent = prompt.origin;
      if (prompt.snippet) {
        promptSnippetEl.textContent = prompt.snippet;
        promptSnippetEl.hidden = false;
      } else {
        promptSnippetEl.textContent = "";
        promptSnippetEl.hidden = true;
      }
      setPromptError("");
      rewritePromptBanner.hidden = false;
    } catch {
      // Ignore transient load error.
    }
  }

  async function handlePromptChoice(enabled) {
    if (!activePrompt) return;
    promptEnableBtn.disabled = true;
    promptKeepBtn.disabled = true;
    setPromptError("");
    try {
      await postRewrite({ origin: activePrompt.origin, enabled });
      const target = activePrompt.url;
      clearPromptQueryParam();
      if (isSafeTunnHTTPURL(target)) {
        window.location.href = target;
        return;
      }
      rewritePromptBanner.hidden = true;
      activePrompt = null;
      await fetchStatus();
    } catch (err) {
      setPromptError(`Failed to save preference: ${err.message}`);
      promptEnableBtn.disabled = false;
      promptKeepBtn.disabled = false;
    }
  }

  function makePill(label, variant) {
    const span = document.createElement("span");
    span.className = `pill pill-${variant}`;
    span.textContent = label;
    return span;
  }

  function renderPACState(dev, force = false) {
    const applied = Array.isArray(dev.applied) ? dev.applied : [];
    const conflicts = Array.isArray(dev.conflicts) ? dev.conflicts : [];
    const signature = JSON.stringify({
      applied,
      conflicts,
      unsupported: Boolean(dev.unsupported),
      unsupported_reason: dev.unsupported_reason || "",
      pac_state: dev.pac_state || "",
      pacExpanded,
    });
    if (!force && signature === lastPACSignature) return;
    lastPACSignature = signature;

    kvPACState.textContent = "";
    const block = document.createElement("div");
    block.className = "pac-block";

    if (applied.length > 0) {
      const summary = document.createElement("div");
      summary.className = "pac-summary";
      summary.appendChild(makePill("Active", "ok"));

      const count = document.createElement("span");
      count.className = "pac-count";
      count.textContent = `${applied.length} ${applied.length === 1 ? "interface" : "interfaces"}`;
      summary.appendChild(count);
      block.appendChild(summary);

      const list = document.createElement("div");
      list.className = "chip-list";
      const limit = pacExpanded ? applied.length : Math.min(applied.length, MAX_VISIBLE_INTERFACES);
      for (let i = 0; i < limit; i++) {
        const chip = document.createElement("span");
        chip.className = "chip";
        chip.textContent = applied[i];
        list.appendChild(chip);
      }

      if (applied.length > MAX_VISIBLE_INTERFACES) {
        const toggleChip = document.createElement("button");
        toggleChip.type = "button";
        toggleChip.className = "chip chip-toggle";
        toggleChip.textContent = pacExpanded
          ? "Show less"
          : `+${applied.length - MAX_VISIBLE_INTERFACES} more`;
        toggleChip.addEventListener("click", () => {
          pacExpanded = !pacExpanded;
          if (lastDev) renderPACState(lastDev, true);
        });
        list.appendChild(toggleChip);
      }

      block.appendChild(list);
    } else if (conflicts.length > 0) {
      const summary = document.createElement("div");
      summary.className = "pac-summary";
      summary.appendChild(makePill("Conflict", "warn"));
      block.appendChild(summary);

      const list = document.createElement("div");
      list.className = "conflict-list";
      for (const c of conflicts) {
        const item = document.createElement("div");
        item.className = "conflict-item";

        const target = document.createElement("span");
        target.className = "conflict-target";
        target.textContent = c.target || "system";
        item.appendChild(target);

        if (c.detail) {
          item.appendChild(document.createTextNode(`: ${c.detail}`));
        }
        list.appendChild(item);
      }
      block.appendChild(list);
    } else if (dev.unsupported) {
      const summary = document.createElement("div");
      summary.className = "pac-summary";
      summary.appendChild(makePill("Manual", "warn"));

      const reason = document.createElement("span");
      reason.className = "pac-reason";
      reason.textContent = dev.unsupported_reason || "Automatic system PAC is unavailable";
      summary.appendChild(reason);
      block.appendChild(summary);
    } else {
      const summary = document.createElement("div");
      summary.className = "pac-summary";
      const label = dev.pac_state && dev.pac_state !== "off" ? capitalize(dev.pac_state) : "Off";
      summary.appendChild(makePill(label, "muted"));
      block.appendChild(summary);
    }

    kvPACState.appendChild(block);
  }

  function renderWebProxyRow(enabled) {
    stDevWeb.textContent = "";
    const wrap = document.createElement("span");
    wrap.className = enabled ? "inline-status" : "inline-status is-off";

    const dot = document.createElement("span");
    dot.className = enabled ? "mini-dot ok" : "mini-dot";
    dot.setAttribute("aria-hidden", "true");

    wrap.appendChild(dot);
    wrap.appendChild(document.createTextNode(enabled ? "Enabled" : "Disabled"));
    stDevWeb.appendChild(wrap);
  }

  function renderStatus(data) {
    connDot.className = "dot ok";
    const dev = data.device || {};
    lastDev = dev;
    webEnabled = Boolean(dev.web_enabled);

    listenMeta.textContent = dev.listen || "local";
    listenMeta.classList.remove("is-disconnected");
    listenMeta.title = dev.listen ? `http://${dev.listen}` : "Local device panel";

    webToggle.disabled = busy;
    webToggle.setAttribute("aria-checked", String(webEnabled));
    webToggleLabel.textContent = webEnabled ? "ON" : "OFF";

    const proxyURL = dev.listen ? `http://${dev.listen}` : "";
    setCopyField(kvListen, copyListenBtn, proxyURL);
    setCopyField(kvPAC, copyPACBtn, dev.pac || "");
    renderPACState(dev);
    renderRewriteSection(dev);
    if (dev.exit) {
      renderExitSection(dev.exit);
    }

    if (dev.rules) {
      rulesBox.hidden = false;
      if (dev.conflicts && dev.conflicts.length > 0) {
        rulesReason.textContent = "Another proxy manager owns the system slot. Add these rules:";
      } else {
        rulesReason.textContent = dev.unsupported_reason || "Automatic system PAC is unavailable here. Add these rules:";
      }
      rulesPre.textContent = dev.rules;
    } else {
      rulesBox.hidden = true;
      rulesPre.textContent = "";
    }

    // Device card
    if (dev.running) {
      setPill(stDevBadge, "Running", "ok");
    } else if (dev.installed) {
      setPill(stDevBadge, "Stopped", "warn");
    } else {
      setPill(stDevBadge, "Not running", "muted");
    }

    renderWebProxyRow(webEnabled);
    setServiceField(stDevMode, stDevUnitRow, stDevUnit, copyDevUnitBtn, dev.mode, dev.unit_path);
    setMonoValue(stDevRelay, dev.relay);
    setCopyField(stDevLog, copyDevLogBtn, dev.log_path || "", shortenHomePath(dev.log_path || ""));

    // Node Daemon card
    if (data.running) {
      const stateLabel = capitalize(data.state || "running");
      setPill(stNodeBadge, stateLabel, "ok");
      if (data.pid) {
        stNodePid.textContent = `pid ${data.pid}`;
        stNodePid.hidden = false;
      } else {
        stNodePid.hidden = true;
      }
    } else {
      setPill(stNodeBadge, "Stopped", "muted");
      stNodePid.hidden = true;
    }

    setMonoValue(stNodeName, data.node);
    setMonoValue(stNodeRoom, data.room);
    setMonoValue(stNodeRelay, data.relay);
    if (data.relay && data.transport) {
      stNodeTransport.textContent = data.transport;
      stNodeTransport.hidden = false;
    } else {
      stNodeTransport.textContent = "";
      stNodeTransport.hidden = true;
    }

    setServiceField(stNodeMode, stNodeUnitRow, stNodeUnit, copyNodeUnitBtn, data.mode, data.unit_path);
    setCopyField(stNodeLog, copyNodeLogBtn, data.log_path || "", shortenHomePath(data.log_path || ""));
  }

  async function fetchStatus() {
    try {
      const res = await fetch("/v1/status", { cache: "no-store" });
      if (!res.ok) throw new Error(`HTTP ${res.status}`);
      const data = await res.json();
      renderStatus(data);
    } catch {
      connDot.className = "dot err";
      listenMeta.textContent = "disconnected";
      listenMeta.classList.add("is-disconnected");
    }
  }

  async function toggleWeb() {
    if (busy) return;
    busy = true;
    webToggle.disabled = true;
    setError("");
    try {
      const res = await fetch("/v1/web", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ enabled: !webEnabled }),
      });
      const body = await res.json().catch(() => ({}));
      if (!res.ok) {
        throw new Error(body.error || `HTTP ${res.status}`);
      }
      await fetchStatus();
    } catch (err) {
      setError(`Failed to toggle proxy: ${err.message}`);
    } finally {
      busy = false;
      webToggle.disabled = false;
    }
  }

  function setStreamState(state, label) {
    logStreamState.dataset.state = state;
    logStreamText.textContent = label;
  }

  function connectLogs() {
    const es = new EventSource("/v1/logs?n=200&follow=1");
    es.onopen = () => {
      logOutput.textContent = "";
      setStreamState("live", "live");
    };
    es.onmessage = (ev) => {
      logOutput.textContent += ev.data + "\n";
      if (autoScroll) {
        logOutput.scrollTop = logOutput.scrollHeight;
      }
    };
    es.onerror = () => {
      setStreamState("reconnecting", "reconnecting…");
    };
  }

  webToggle.addEventListener("click", toggleWeb);
  exitToggle.addEventListener("click", () => {
    if (exitEnabled) {
      postExit({ enabled: false });
    } else {
      const node = exitNodeSelect.value || exitSelectedDraft;
      if (!node) return;
      postExit({ enabled: true, node });
    }
  });
  exitNodeSelect.addEventListener("change", () => {
    exitSelectedDraft = exitNodeSelect.value;
    if (exitEnabled && exitSelectedDraft) {
      postExit({ enabled: true, node: exitSelectedDraft });
    }
  });
  refreshBtn.addEventListener("click", () => {
    fetchStatus();
    fetchExit(true);
  });

  rewriteDefaultToggle.addEventListener("click", () => {
    updateRewrite({ default: !rewriteDefault });
  });

  rewriteAddForm.addEventListener("submit", async (ev) => {
    ev.preventDefault();
    if (rewriteBusy) return;
    const raw = rewriteAddInput.value.trim();
    if (!raw) return;
    const ok = await updateRewrite({ origin: raw, enabled: true });
    if (ok) {
      rewriteAddInput.value = "";
    }
  });

  promptEnableBtn.addEventListener("click", () => handlePromptChoice(true));
  promptKeepBtn.addEventListener("click", () => handlePromptChoice(false));
  promptDismissBtn.addEventListener("click", () => {
    rewritePromptBanner.hidden = true;
    activePrompt = null;
    clearPromptQueryParam();
  });

  wireCopyButton(copyListenBtn, () => copyListenBtn.dataset.copyValue);
  wireCopyButton(copyPACBtn, () => copyPACBtn.dataset.copyValue);
  wireCopyButton(copyExitSocks5Btn, () => copyExitSocks5Btn.dataset.copyValue);
  wireCopyButton(copyExitHttpBtn, () => copyExitHttpBtn.dataset.copyValue);
  wireCopyButton(copyDevUnitBtn, () => copyDevUnitBtn.dataset.copyValue);
  wireCopyButton(copyDevLogBtn, () => copyDevLogBtn.dataset.copyValue);
  wireCopyButton(copyNodeUnitBtn, () => copyNodeUnitBtn.dataset.copyValue);
  wireCopyButton(copyNodeLogBtn, () => copyNodeLogBtn.dataset.copyValue);
  wireCopyButton(copyRulesBtn, () => rulesPre.textContent, "Copy rules");
  wireCopyButton(logCopyBtn, () => logOutput.textContent, "Copy");

  logAutoscrollBtn.addEventListener("click", () => {
    autoScroll = !autoScroll;
    logAutoscrollBtn.setAttribute("aria-pressed", String(autoScroll));
    if (autoScroll) {
      logOutput.scrollTop = logOutput.scrollHeight;
    }
  });

  logClearBtn.addEventListener("click", () => {
    logOutput.textContent = "";
  });

  loadRewritePrompt();
  fetchStatus();
  fetchExit(false);
  setInterval(fetchStatus, 3000);
  connectLogs();
})();
