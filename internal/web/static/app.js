(() => {
  const state = {
    overview: null,
    history: [],
    filterType: "all",
    search: "",
    historyTargetId: "",
    editingTarget: null,
    pingingIds: new Set(),
  };

  const els = {
    serverMeta: document.getElementById("serverMeta"),
    statTotal: document.getElementById("statTotal"),
    statEnabledMeta: document.getElementById("statEnabledMeta"),
    statHealthy: document.getElementById("statHealthy"),
    statFailing: document.getElementById("statFailing"),
    statPaused: document.getElementById("statPaused"),
    statPendingMeta: document.getElementById("statPendingMeta"),
    targetsContainer: document.getElementById("targetsContainer"),
    historyBody: document.getElementById("historyBody"),
    historyFilter: document.getElementById("historyFilter"),
    searchInput: document.getElementById("searchInput"),
    pingAllBtn: document.getElementById("pingAllBtn"),
    addTargetBtn: document.getElementById("addTargetBtn"),
    refreshBtn: document.getElementById("refreshBtn"),
    themeToggleBtn: document.getElementById("themeToggleBtn"),
    themeIcon: document.getElementById("themeIcon"),
    toastContainer: document.getElementById("toastContainer"),

    // Modal
    modal: document.getElementById("targetModal"),
    modalTitle: document.getElementById("modalTitle"),
    closeModalBtn: document.getElementById("closeModalBtn"),
    cancelModalBtn: document.getElementById("cancelModalBtn"),
    form: document.getElementById("targetForm"),
    fieldId: document.getElementById("fieldId"),
    fieldType: document.getElementById("fieldType"),
    fieldName: document.getElementById("fieldName"),
    fieldTimeout: document.getElementById("fieldTimeout"),
    fieldUrl: document.getElementById("fieldUrl"),
    labelUrl: document.getElementById("labelUrl"),
    hintUrl: document.getElementById("hintUrl"),
    fieldApiKey: document.getElementById("fieldApiKey"),
    apiKeyField: document.getElementById("apiKeyField"),
    labelApiKey: document.getElementById("labelApiKey"),
    hintApiKey: document.getElementById("hintApiKey"),
    fieldTable: document.getElementById("fieldTable"),
    fieldSchema: document.getElementById("fieldSchema"),
    fieldQuery: document.getElementById("fieldQuery"),
    fieldMethod: document.getElementById("fieldMethod"),
    fieldHeaders: document.getElementById("fieldHeaders"),
    fieldSchedule: document.getElementById("fieldSchedule"),
    fieldEnabled: document.getElementById("fieldEnabled"),
    supabaseFields: document.getElementById("supabaseFields"),
    postgresFields: document.getElementById("postgresFields"),
    httpFields: document.getElementById("httpFields"),
    testConnBtn: document.getElementById("testConnBtn"),
    testResultBox: document.getElementById("testResultBox"),
    saveTargetBtn: document.getElementById("saveTargetBtn"),
    sqlSnippet: document.getElementById("sqlSnippet"),
  };

  // Theme initialization
  const savedTheme = localStorage.getItem("stay-alive-theme") || "dark";
  applyTheme(savedTheme);

  function applyTheme(theme) {
    document.documentElement.setAttribute("data-theme", theme);
    localStorage.setItem("stay-alive-theme", theme);
    els.themeIcon.textContent = theme === "dark" ? "☀" : "☾";
  }

  els.themeToggleBtn.addEventListener("click", () => {
    const current = document.documentElement.getAttribute("data-theme");
    applyTheme(current === "dark" ? "light" : "dark");
  });

  // API helper
  async function api(path, options = {}) {
    const res = await fetch(path, {
      headers: { "Content-Type": "application/json", ...(options.headers || {}) },
      ...options,
    });
    const text = await res.text();
    let data = {};
    try {
      data = text ? JSON.parse(text) : {};
    } catch {
      data = { error: text };
    }
    if (!res.ok) {
      throw new Error(data.error || `Request failed (${res.status})`);
    }
    return data;
  }

  function showToast(message, isError = false) {
    const el = document.createElement("div");
    el.className = `toast${isError ? " error" : ""}`;
    el.textContent = message;
    els.toastContainer.appendChild(el);
    setTimeout(() => el.remove(), 4000);
  }

  function escapeHtml(str) {
    return String(str ?? "")
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;");
  }

  function formatRelativeTime(iso) {
    if (!iso) return "—";
    const diffMs = Date.now() - new Date(iso).getTime();
    const absSec = Math.round(Math.abs(diffMs) / 1000);
    const future = diffMs < 0;
    let label;
    if (absSec < 60) label = `${absSec}s`;
    else if (absSec < 3600) label = `${Math.floor(absSec / 60)}m`;
    else if (absSec < 86400) label = `${Math.floor(absSec / 3600)}h ${Math.floor((absSec % 3600) / 60)}m`;
    else label = `${Math.floor(absSec / 86400)}d ${Math.floor((absSec % 86400) / 3600)}h`;
    return future ? `in ${label}` : `${label} ago`;
  }

  function formatDateTime(iso) {
    if (!iso) return "—";
    return new Date(iso).toLocaleString();
  }

  async function refreshAll() {
    try {
      const [overview, hist] = await Promise.all([
        api("/api/overview"),
        api(`/api/history?limit=60${state.historyTargetId ? `&targetId=${encodeURIComponent(state.historyTargetId)}` : ""}`),
      ]);
      state.overview = overview;
      state.history = hist.entries || [];
      render();
    } catch (err) {
      showToast(err.message, true);
    }
  }

  function render() {
    if (!state.overview) return;
    const { summary, targets, timezone, version, storage } = state.overview;

    const storageShort = storage ? storage.split(" (")[0] : "";
    els.serverMeta.textContent = `v${version} • ${storageShort ? `${storageShort} • ` : ""}Cron TZ: ${timezone} • ${summary.enabled} active job${summary.enabled === 1 ? "" : "s"}`;
    els.serverMeta.title = storage ? `Storage: ${storage}` : "";
    els.statTotal.textContent = summary.total;
    els.statEnabledMeta.textContent = `${summary.enabled} active cron job${summary.enabled === 1 ? "" : "s"}`;
    els.statHealthy.textContent = summary.healthy;
    els.statFailing.textContent = summary.failing;
    els.statPaused.textContent = summary.paused + summary.pending;
    els.statPendingMeta.textContent = `${summary.paused} paused · ${summary.pending} pending`;

    // Sync history filter dropdown
    const prevSelected = els.historyFilter.value;
    els.historyFilter.innerHTML = `<option value="">All targets</option>` +
      targets.map((t) => `<option value="${escapeHtml(t.id)}">${escapeHtml(t.name)}</option>`).join("");
    els.historyFilter.value = prevSelected;
    // The filtered target may have been deleted, which resets the dropdown
    // to "All targets". Keep the state in step and reload the history.
    if (els.historyFilter.value !== state.historyTargetId) {
      state.historyTargetId = els.historyFilter.value;
      refreshAll();
    }

    renderTargets(targets);
    renderHistory(state.history);
  }

  function renderTargets(targets) {
    const q = state.search.trim().toLowerCase();
    const filtered = targets.filter((t) => {
      if (state.filterType !== "all" && t.type !== state.filterType) return false;
      if (!q) return true;
      return (
        t.name.toLowerCase().includes(q) ||
        t.url.toLowerCase().includes(q) ||
        (t.table && t.table.toLowerCase().includes(q)) ||
        t.type.toLowerCase().includes(q)
      );
    });

    if (filtered.length === 0) {
      els.targetsContainer.innerHTML = `
        <div class="empty-state">
          <h3>${targets.length === 0 ? "No keep-alive targets yet" : "No targets match your filter"}</h3>
          <p>${targets.length === 0 ? "Add a Supabase project, Upstash Redis database, Postgres database, or HTTP endpoint to start scheduled pings." : "Try clearing your search or selecting another service type."}</p>
          ${targets.length === 0 ? `<button class="btn btn-primary" type="button" id="emptyAddBtn">+ Add Your First Target</button>` : ""}
        </div>
      `;
      const emptyBtn = document.getElementById("emptyAddBtn");
      if (emptyBtn) emptyBtn.addEventListener("click", () => openModal(null));
      return;
    }

    els.targetsContainer.innerHTML = filtered.map((t) => {
      const last = t.stats?.lastResult;
      const statusClass = !t.enabled ? "paused" : !last ? "pending" : last.success ? "healthy" : "failing";
      const isPinging = state.pingingIds.has(t.id);

      let endpointMeta = escapeHtml(t.url);
      if (t.type === "supabase" && t.table) {
        endpointMeta += ` · table: ${escapeHtml(t.table)}`;
      } else if (t.type === "postgres" && t.query) {
        endpointMeta += ` · ${escapeHtml(t.query)}`;
      }

      const recent = (t.stats?.recent || []).slice(0, 20).reverse();
      const padCount = Math.max(0, 20 - recent.length);
      const barsHtml = [
        ...Array(padCount).fill(`<span class="spark-bar" title="No data"></span>`),
        ...recent.map((r) => {
          const title = `${formatDateTime(r.timestamp)} — ${r.success ? "OK" : "FAIL"} (${r.latencyMs}ms)${r.error ? `: ${r.error}` : ""}`;
          return `<span class="spark-bar ${r.success ? "ok" : "fail"}" title="${escapeHtml(title)}"></span>`;
        }),
      ].join("");

      const uptimeLabel = t.stats?.uptimePercent != null
        ? `${t.stats.uptimePercent.toFixed(0)}% (${t.stats.totalPings})`
        : "No pings yet";

      let lastBoxHtml = `<div class="last-message">Waiting for first ping…</div>`;
      if (last) {
        const detail = last.success ? `${last.message} (${last.latencyMs}ms)` : `${last.error || last.message}`;
        lastBoxHtml = `<div class="last-message ${last.success ? "ok" : "fail"}" title="${escapeHtml(detail)}">${escapeHtml(detail)}</div>`;
      }

      return `
        <article class="target-card ${!t.enabled ? "is-paused" : ""}" data-id="${escapeHtml(t.id)}">
          <div class="target-top">
            <div>
              <div class="target-title-row">
                <span class="status-dot ${statusClass}" title="${statusClass}"></span>
                <span class="target-name">${escapeHtml(t.name)}</span>
                <span class="type-badge type-${escapeHtml(t.type)}">${escapeHtml(t.type)}</span>
              </div>
              <div class="target-endpoint">${endpointMeta}</div>
            </div>
          </div>

          <div class="target-meta-grid">
            <div class="meta-item">
              <span class="meta-label">Schedule</span>
              <span class="meta-val">${escapeHtml(t.schedule)}</span>
            </div>
            <div class="meta-item">
              <span class="meta-label">Next Run</span>
              <span class="meta-val" title="${escapeHtml(formatDateTime(t.nextRun))}">${t.enabled && t.nextRun ? formatRelativeTime(t.nextRun) : "Paused"}</span>
            </div>
            <div class="meta-item">
              <span class="meta-label">Last Ping</span>
              <span class="meta-val" title="${escapeHtml(formatDateTime(last?.timestamp))}">${last ? formatRelativeTime(last.timestamp) : "Never"}</span>
            </div>
            <div class="meta-item">
              <span class="meta-label">Latency</span>
              <span class="meta-val">${last ? `${last.latencyMs} ms` : "—"}</span>
            </div>
          </div>

          <div class="sparkline-row">
            <div class="sparkline" aria-label="Recent ping history">${barsHtml}</div>
            <span class="uptime-pill">${uptimeLabel}</span>
          </div>

          ${lastBoxHtml}

          <div class="target-actions">
            <button class="btn btn-secondary btn-sm action-ping" data-id="${escapeHtml(t.id)}" ${isPinging ? "disabled" : ""}>
              ${isPinging ? "Pinging…" : "Ping Now"}
            </button>
            <div class="target-actions-group">
              <button class="btn btn-ghost btn-sm action-toggle" data-id="${escapeHtml(t.id)}">
                ${t.enabled ? "Pause" : "Resume"}
              </button>
              <button class="btn btn-ghost btn-sm action-edit" data-id="${escapeHtml(t.id)}">Edit</button>
              <button class="btn btn-danger-ghost btn-sm action-delete" data-id="${escapeHtml(t.id)}">Delete</button>
            </div>
          </div>
        </article>
      `;
    }).join("");
  }

  function renderHistory(entries) {
    if (!entries || entries.length === 0) {
      els.historyBody.innerHTML = `<tr><td colspan="7" class="empty-cell">No ping history yet. Click "Ping Now" or wait for the next scheduled run.</td></tr>`;
      return;
    }

    els.historyBody.innerHTML = entries.map((e) => `
      <tr>
        <td class="mono" title="${escapeHtml(formatDateTime(e.timestamp))}">${escapeHtml(formatRelativeTime(e.timestamp))}</td>
        <td><strong>${escapeHtml(e.targetName)}</strong></td>
        <td><span class="type-badge type-${escapeHtml(e.targetType)}">${escapeHtml(e.targetType)}</span></td>
        <td class="mono">${escapeHtml(e.trigger || "cron")}</td>
        <td><span class="status-pill ${e.success ? "ok" : "fail"}">${e.success ? "OK" : "FAIL"}</span></td>
        <td class="mono">${e.latencyMs} ms</td>
        <td class="muted">${escapeHtml(e.success ? e.message : (e.error || e.message))}</td>
      </tr>
    `).join("");
  }

  // Target card event delegation
  els.targetsContainer.addEventListener("click", async (ev) => {
    const btn = ev.target.closest("button");
    if (!btn) return;
    const id = btn.dataset.id;
    if (!id) return;

    if (btn.classList.contains("action-ping")) {
      state.pingingIds.add(id);
      render();
      try {
        const res = await api(`/api/targets/${encodeURIComponent(id)}/ping`, { method: "POST" });
        showToast(res.success ? `${res.targetName}: ${res.message} (${res.latencyMs}ms)` : `${res.targetName}: ${res.error}`, !res.success);
      } catch (err) {
        showToast(err.message, true);
      } finally {
        state.pingingIds.delete(id);
        await refreshAll();
      }
    } else if (btn.classList.contains("action-toggle")) {
      try {
        const updated = await api(`/api/targets/${encodeURIComponent(id)}/toggle`, { method: "POST" });
        showToast(`${updated.name} ${updated.enabled ? "resumed" : "paused"}`);
        await refreshAll();
      } catch (err) {
        showToast(err.message, true);
      }
    } else if (btn.classList.contains("action-edit")) {
      const target = state.overview?.targets.find((t) => t.id === id);
      if (target) openModal(target);
    } else if (btn.classList.contains("action-delete")) {
      const target = state.overview?.targets.find((t) => t.id === id);
      if (!confirm(`Delete target "${target?.name || id}" and its ping history?`)) return;
      try {
        await api(`/api/targets/${encodeURIComponent(id)}`, { method: "DELETE" });
        showToast(`Deleted "${target?.name || id}"`);
        await refreshAll();
      } catch (err) {
        showToast(err.message, true);
      }
    }
  });

  // Filters & toolbar
  document.querySelectorAll(".filter-tab").forEach((tab) => {
    tab.addEventListener("click", () => {
      document.querySelectorAll(".filter-tab").forEach((t) => t.classList.remove("active"));
      tab.classList.add("active");
      state.filterType = tab.dataset.type;
      render();
    });
  });

  els.searchInput.addEventListener("input", () => {
    state.search = els.searchInput.value;
    render();
  });

  els.historyFilter.addEventListener("change", () => {
    state.historyTargetId = els.historyFilter.value;
    refreshAll();
  });

  els.refreshBtn.addEventListener("click", refreshAll);

  els.pingAllBtn.addEventListener("click", async () => {
    els.pingAllBtn.disabled = true;
    els.pingAllBtn.textContent = "Pinging…";
    try {
      const data = await api("/api/ping-all", { method: "POST" });
      const results = data.results || [];
      const okCount = results.filter((r) => r.success).length;
      const skipped = results.filter((r) => r.skipped).length;
      const failed = results.length - okCount - skipped;
      const skippedNote = skipped ? `, ${skipped} skipped (already running)` : "";
      showToast(`Pinged ${results.length} target(s): ${okCount} healthy, ${failed} failed${skippedNote}`, failed > 0);
      await refreshAll();
    } catch (err) {
      showToast(err.message, true);
    } finally {
      els.pingAllBtn.disabled = false;
      els.pingAllBtn.textContent = "Ping All";
    }
  });

  // Modal logic
  els.addTargetBtn.addEventListener("click", () => openModal(null));
  els.closeModalBtn.addEventListener("click", closeModal);
  els.cancelModalBtn.addEventListener("click", closeModal);
  els.modal.addEventListener("click", (e) => {
    if (e.target === els.modal) closeModal();
  });
  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape" && !els.modal.classList.contains("hidden")) closeModal();
  });

  document.querySelectorAll(".type-card").forEach((card) => {
    card.addEventListener("click", () => setFormType(card.dataset.value));
  });

  document.querySelectorAll(".chip").forEach((chip) => {
    chip.addEventListener("click", () => {
      els.fieldSchedule.value = chip.dataset.cron;
    });
  });

  els.sqlSnippet.addEventListener("click", () => {
    navigator.clipboard?.writeText(els.sqlSnippet.textContent);
    showToast("Copied SQL snippet to clipboard");
  });

  function isHttpUrl(value) {
    return /^https?:\/\//i.test((value || "").trim());
  }

  // The key/token field is used by Supabase (API key) and by Upstash when the
  // REST URL is used (rediss:// URLs carry their password inline).
  function syncApiKeyField() {
    const type = els.fieldType.value;
    const editing = Boolean(state.editingTarget);
    const needsKey = type === "supabase" || (type === "upstash" && (isHttpUrl(els.fieldUrl.value) || !els.fieldUrl.value.trim()));
    els.apiKeyField.classList.toggle("hidden", !needsKey);
    els.fieldApiKey.required = needsKey && !(editing && state.editingTarget.hasApiKey);
    if (type === "upstash") {
      els.labelApiKey.textContent = "REST Token";
      els.fieldApiKey.placeholder = editing && state.editingTarget.hasApiKey
        ? `Stored (${state.editingTarget.apiKeyPreview}) — leave blank to keep`
        : "UPSTASH_REDIS_REST_TOKEN (AX…)";
    } else if (type === "supabase") {
      els.labelApiKey.textContent = "API Key (anon / publishable key)";
      els.fieldApiKey.placeholder = editing && state.editingTarget.hasApiKey
        ? `Stored (${state.editingTarget.apiKeyPreview}) — leave blank to keep`
        : "sb_publishable_… or eyJhbGciOi…";
    }
  }

  els.fieldUrl.addEventListener("input", syncApiKeyField);

  function setFormType(type) {
    els.fieldType.value = type;
    document.querySelectorAll(".type-card").forEach((c) => {
      c.classList.toggle("active", c.dataset.value === type);
    });

    els.supabaseFields.classList.toggle("hidden", type !== "supabase");
    els.postgresFields.classList.toggle("hidden", type !== "postgres");
    els.httpFields.classList.toggle("hidden", type !== "http");

    const editing = Boolean(state.editingTarget);
    if (type === "supabase") {
      els.labelUrl.textContent = "Supabase Project URL";
      els.fieldUrl.placeholder = "https://your-project-ref.supabase.co";
      els.hintUrl.textContent = "Supabase Dashboard → Project Settings → Data API (URL) and API Keys (publishable / anon key).";
    } else if (type === "upstash") {
      els.labelUrl.textContent = "Upstash REST URL or Redis URL";
      els.fieldUrl.placeholder = "https://your-db.upstash.io  or  rediss://default:password@your-db.upstash.io:6379";
      els.hintUrl.textContent = editing
        ? "Leave a masked URL as-is to keep the stored password."
        : "Upstash Console → your database → REST API (URL + token), or the rediss:// connection string.";
    } else if (type === "redis") {
      els.labelUrl.textContent = "Redis Connection URL";
      els.fieldUrl.placeholder = "rediss://default:password@your-instance.upstash.io:6379";
      els.hintUrl.textContent = editing
        ? "Leave masked URL as-is to keep the stored password, or paste a new full URL."
        : "Supports both redis:// and TLS rediss:// URLs.";
    } else if (type === "postgres") {
      els.labelUrl.textContent = "PostgreSQL Connection String";
      els.fieldUrl.placeholder = "postgresql://postgres.ref:password@aws-0-region.pooler.supabase.com:6543/postgres";
      els.hintUrl.textContent = editing
        ? "Leave masked URL as-is to keep the stored password, or paste a new connection string."
        : "Works with Supabase Transaction Pooler (port 6543), Session Pooler (5432), or Neon/Render Postgres.";
    } else {
      els.labelUrl.textContent = "HTTP Endpoint URL";
      els.fieldUrl.placeholder = "https://my-service.onrender.com/health";
      els.hintUrl.textContent = "Any HTTP/HTTPS endpoint that responds with a 2xx status code.";
    }
    syncApiKeyField();
  }

  function openModal(target) {
    state.editingTarget = target;
    els.testResultBox.classList.add("hidden");
    els.testResultBox.textContent = "";

    if (target) {
      els.modalTitle.textContent = `Edit ${target.name}`;
      els.saveTargetBtn.textContent = "Save Changes";
      els.fieldId.value = target.id;
      els.fieldName.value = target.name;
      els.fieldTimeout.value = target.timeoutSeconds || 10;
      els.fieldUrl.value = target.url;
      els.fieldApiKey.value = "";
      els.fieldTable.value = target.table || "";
      els.fieldSchema.value = target.schema || "public";
      els.fieldQuery.value = target.query || "SELECT 1";
      els.fieldMethod.value = target.method || "GET";
      els.fieldHeaders.value = target.headers ? JSON.stringify(target.headers) : "";
      els.fieldSchedule.value = target.schedule;
      els.fieldEnabled.checked = target.enabled;
      setFormType(target.type);
    } else {
      els.modalTitle.textContent = "Add Keep-Alive Target";
      els.saveTargetBtn.textContent = "Save Target";
      els.fieldId.value = "";
      els.fieldName.value = "";
      els.fieldTimeout.value = 10;
      els.fieldUrl.value = "";
      els.fieldApiKey.value = "";
      els.fieldTable.value = "";
      els.fieldSchema.value = "public";
      els.fieldQuery.value = "SELECT 1";
      els.fieldMethod.value = "GET";
      els.fieldHeaders.value = "";
      els.fieldSchedule.value = "0 9 * * *";
      els.fieldEnabled.checked = true;
      setFormType("supabase");
    }

    els.modal.classList.remove("hidden");
    els.fieldName.focus();
  }

  function closeModal() {
    els.modal.classList.add("hidden");
    state.editingTarget = null;
  }

  function collectFormPayload() {
    const type = els.fieldType.value;
    const payload = {
      id: els.fieldId.value || undefined,
      name: els.fieldName.value.trim(),
      type,
      url: els.fieldUrl.value.trim(),
      schedule: els.fieldSchedule.value.trim(),
      enabled: els.fieldEnabled.checked,
      timeoutSeconds: parseInt(els.fieldTimeout.value, 10) || 10,
    };

    if (type === "supabase") {
      payload.apiKey = els.fieldApiKey.value.trim();
      payload.table = els.fieldTable.value.trim();
      payload.schema = els.fieldSchema.value.trim();
    } else if (type === "upstash") {
      if (isHttpUrl(payload.url)) payload.apiKey = els.fieldApiKey.value.trim();
    } else if (type === "postgres") {
      payload.query = els.fieldQuery.value.trim();
    } else if (type === "http") {
      payload.method = els.fieldMethod.value;
      const rawHeaders = els.fieldHeaders.value.trim();
      if (rawHeaders) {
        try {
          payload.headers = JSON.parse(rawHeaders);
        } catch {
          throw new Error("Optional Headers must be valid JSON (e.g. {\"X-Key\":\"value\"})");
        }
      }
    }
    return payload;
  }

  els.testConnBtn.addEventListener("click", async () => {
    els.testResultBox.classList.add("hidden");
    let payload;
    try {
      payload = collectFormPayload();
    } catch (err) {
      els.testResultBox.className = "test-result fail";
      els.testResultBox.textContent = err.message;
      els.testResultBox.classList.remove("hidden");
      return;
    }

    els.testConnBtn.disabled = true;
    els.testConnBtn.textContent = "Testing…";
    try {
      const res = await api("/api/test-connection", {
        method: "POST",
        body: JSON.stringify(payload),
      });
      els.testResultBox.className = `test-result ${res.success ? "ok" : "fail"}`;
      els.testResultBox.textContent = res.success
        ? `✓ Connected in ${res.latencyMs}ms — ${res.message}`
        : `✕ Failed (${res.latencyMs}ms) — ${res.error || res.message}`;
      els.testResultBox.classList.remove("hidden");
    } catch (err) {
      els.testResultBox.className = "test-result fail";
      els.testResultBox.textContent = `✕ ${err.message}`;
      els.testResultBox.classList.remove("hidden");
    } finally {
      els.testConnBtn.disabled = false;
      els.testConnBtn.textContent = "Test Connection";
    }
  });

  els.form.addEventListener("submit", async (e) => {
    e.preventDefault();
    let payload;
    try {
      payload = collectFormPayload();
    } catch (err) {
      showToast(err.message, true);
      return;
    }

    els.saveTargetBtn.disabled = true;
    try {
      const editingId = els.fieldId.value;
      if (editingId) {
        await api(`/api/targets/${encodeURIComponent(editingId)}`, {
          method: "PUT",
          body: JSON.stringify(payload),
        });
        showToast(`Updated "${payload.name}"`);
      } else {
        await api("/api/targets", {
          method: "POST",
          body: JSON.stringify(payload),
        });
        showToast(`Added "${payload.name}"`);
      }
      closeModal();
      await refreshAll();
    } catch (err) {
      showToast(err.message, true);
    } finally {
      els.saveTargetBtn.disabled = false;
    }
  });

  // Initial load + 30s polling
  refreshAll();
  setInterval(() => {
    if (els.modal.classList.contains("hidden")) {
      refreshAll();
    }
  }, 30000);
})();
