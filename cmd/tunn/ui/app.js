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
  refreshBtn.addEventListener("click", fetchStatus);

  wireCopyButton(copyListenBtn, () => copyListenBtn.dataset.copyValue);
  wireCopyButton(copyPACBtn, () => copyPACBtn.dataset.copyValue);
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

  fetchStatus();
  setInterval(fetchStatus, 3000);
  connectLogs();
})();
