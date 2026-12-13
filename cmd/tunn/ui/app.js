(() => {
  const $ = (id) => document.getElementById(id);

  const connDot = $("conn-dot");
  const listenMeta = $("listen-meta");
  const webToggle = $("web-toggle");
  const webToggleLabel = $("web-toggle-label");
  const kvListen = $("kv-listen");
  const kvPAC = $("kv-pac");
  const kvPACState = $("kv-pac-state");
  const webError = $("web-error");
  const rulesBox = $("rules-box");
  const rulesReason = $("rules-reason");
  const rulesPre = $("rules-pre");
  const copyRules = $("copy-rules");
  const refreshBtn = $("refresh-status");

  const stDevState = $("st-dev-state");
  const stDevMode = $("st-dev-mode");
  const stDevRelay = $("st-dev-relay");
  const stDevLog = $("st-dev-log");
  const stNodeState = $("st-node-state");
  const stNodeID = $("st-node-id");
  const stNodeRelay = $("st-node-relay");
  const stNodeMode = $("st-node-mode");
  const stNodeLog = $("st-node-log");

  const logOutput = $("log-output");
  const logStreamState = $("log-stream-state");
  const logAutoscroll = $("log-autoscroll");
  const logClear = $("log-clear");

  let webEnabled = false;
  let busy = false;

  function setError(msg) {
    if (!msg) {
      webError.hidden = true;
      webError.textContent = "";
      return;
    }
    webError.hidden = false;
    webError.textContent = msg;
  }

  function renderStatus(data) {
    connDot.className = "dot ok";
    const dev = data.device || {};
    webEnabled = Boolean(dev.web_enabled);

    listenMeta.textContent = dev.listen ? `http://${dev.listen}` : "local";
    webToggle.disabled = busy;
    webToggle.setAttribute("aria-checked", String(webEnabled));
    webToggleLabel.textContent = webEnabled ? "ON" : "OFF";

    kvListen.textContent = dev.listen ? `http://${dev.listen}` : "—";
    kvPAC.textContent = dev.pac || "—";

    let pacText = dev.pac_state || "off";
    if (dev.applied && dev.applied.length > 0) {
      pacText = `active (${dev.applied.join(", ")})`;
    } else if (dev.conflicts && dev.conflicts.length > 0) {
      pacText = `conflict (${dev.conflicts.map((c) => `${c.target}: ${c.detail}`).join("; ")})`;
    } else if (dev.unsupported) {
      pacText = `manual (${dev.unsupported_reason || "unsupported desktop"})`;
    }
    kvPACState.textContent = pacText;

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

    stDevState.textContent = dev.running
      ? (webEnabled ? "running · web proxy on" : "running · web proxy off")
      : (dev.installed ? "installed, stopped" : "not running");
    stDevMode.textContent = dev.unit_path ? `${dev.mode} (${dev.unit_path})` : (dev.mode || "none");
    stDevRelay.textContent = dev.relay || "—";
    stDevLog.textContent = dev.log_path || "—";

    if (data.running) {
      const state = data.state || "running";
      stNodeState.textContent = data.pid ? `${state} (pid ${data.pid})` : state;
    } else {
      stNodeState.textContent = "stopped";
    }
    const idParts = [];
    if (data.node) idParts.push(data.node);
    if (data.room) idParts.push(`room ${data.room}`);
    stNodeID.textContent = idParts.length ? idParts.join(" · ") : "—";
    stNodeRelay.textContent = data.relay
      ? (data.transport ? `${data.relay} (${data.transport})` : data.relay)
      : "—";
    stNodeMode.textContent = data.unit_path ? `${data.mode} (${data.unit_path})` : (data.mode || "none");
    stNodeLog.textContent = data.log_path || "—";
  }

  async function fetchStatus() {
    try {
      const res = await fetch("/v1/status", { cache: "no-store" });
      if (!res.ok) throw new Error(`HTTP ${res.status}`);
      const data = await res.json();
      renderStatus(data);
    } catch (err) {
      connDot.className = "dot err";
      listenMeta.textContent = "disconnected";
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

  webToggle.addEventListener("click", toggleWeb);
  refreshBtn.addEventListener("click", fetchStatus);

  copyRules.addEventListener("click", async () => {
    try {
      await navigator.clipboard.writeText(rulesPre.textContent);
      copyRules.textContent = "Copied";
      setTimeout(() => { copyRules.textContent = "Copy rules"; }, 1500);
    } catch {
      copyRules.textContent = "Copy failed";
      setTimeout(() => { copyRules.textContent = "Copy rules"; }, 1500);
    }
  });

  logClear.addEventListener("click", () => {
    logOutput.textContent = "";
  });

  function connectLogs() {
    const es = new EventSource("/v1/logs?n=200&follow=1");
    es.onopen = () => {
      logOutput.textContent = "";
      logStreamState.textContent = "live";
    };
    es.onmessage = (ev) => {
      logOutput.textContent += ev.data + "\n";
      if (logAutoscroll.checked) {
        logOutput.scrollTop = logOutput.scrollHeight;
      }
    };
    es.onerror = () => {
      logStreamState.textContent = "reconnecting…";
    };
  }

  fetchStatus();
  setInterval(fetchStatus, 3000);
  connectLogs();
})();
