// Squelchbeat frameworkless ES module: persistent player, SSE live feed,
// bounded in-memory chat store, enhanced navigation, and Canvas 2D charts.

const MAX_CACHED_ITEMS = 1000;

const playerDock = document.getElementById("player-dock");
const audioEl = document.getElementById("audio-player");
const playerTitle = document.getElementById("player-title");
const playerSub = document.getElementById("player-sub");
const playerSpeed = document.getElementById("player-speed");
const playerDownload = document.getElementById("player-download");
const playerRawBtn = document.getElementById("player-raw-btn");
const playerCloseBtn = document.getElementById("player-close-btn");

let currentPlayback = {
  turnId: null,
  audioUrl: "",
  rawUrl: "",
  usingRaw: false,
};

function loadPlayerPrefs() {
  try {
    const rate = parseFloat(localStorage.getItem("sb-playback-rate") || "1");
    if (audioEl && [0.85, 1, 1.25].includes(rate)) {
      audioEl.playbackRate = rate;
      if (playerSpeed) playerSpeed.value = String(rate);
    }
  } catch (_) {}
}

export function playAudioItem({ turnId, audioUrl, rawUrl, title, subtitle }) {
  if (!audioEl || !audioUrl) return;
  currentPlayback = {
    turnId: turnId || null,
    audioUrl,
    rawUrl: rawUrl || "",
    usingRaw: false,
  };

  if (playerDock) playerDock.hidden = false;
  if (playerTitle) playerTitle.textContent = title || "Transmission";
  if (playerSub) playerSub.textContent = subtitle || "";
  if (playerDownload) {
    playerDownload.href = audioUrl + (audioUrl.includes("?") ? "&download=1" : "?download=1");
  }
  if (playerRawBtn) {
    playerRawBtn.hidden = !rawUrl;
    playerRawBtn.textContent = "Raw";
    playerRawBtn.setAttribute("aria-pressed", "false");
  }

  // Highlight active row without disturbing selection or scroll.
  document.querySelectorAll(".sb-msg.is-playing").forEach((el) => el.classList.remove("is-playing"));
  if (turnId) {
    const row = document.querySelector(`.sb-msg[data-turn-id="${CSS.escape(String(turnId))}"]`);
    if (row) row.classList.add("is-playing");
  }

  audioEl.src = audioUrl;
  loadPlayerPrefs();
  audioEl.play().catch(() => {});
}

if (playerSpeed && audioEl) {
  playerSpeed.addEventListener("change", () => {
    const rate = parseFloat(playerSpeed.value);
    if (!Number.isNaN(rate)) {
      audioEl.playbackRate = rate;
      try {
        localStorage.setItem("sb-playback-rate", String(rate));
      } catch (_) {}
    }
  });
}

if (playerRawBtn && audioEl) {
  playerRawBtn.addEventListener("click", () => {
    if (!currentPlayback.rawUrl) return;
    currentPlayback.usingRaw = !currentPlayback.usingRaw;
    const target = currentPlayback.usingRaw ? currentPlayback.rawUrl : currentPlayback.audioUrl;
    playerRawBtn.textContent = currentPlayback.usingRaw ? "Cropped" : "Raw";
    playerRawBtn.setAttribute("aria-pressed", String(currentPlayback.usingRaw));
    if (playerDownload) {
      playerDownload.href = target + (target.includes("?") ? "&download=1" : "?download=1");
    }
    audioEl.src = target;
    audioEl.play().catch(() => {});
  });
}

if (playerCloseBtn && playerDock && audioEl) {
  playerCloseBtn.addEventListener("click", () => {
    audioEl.pause();
    playerDock.hidden = true;
    document.querySelectorAll(".sb-msg.is-playing").forEach((el) => el.classList.remove("is-playing"));
  });
}

// Delegated click & keyboard playback for chat rows and recording play buttons.
function activatePlayableTarget(el) {
  const audioUrl = el.dataset.audioUrl;
  if (!audioUrl) return;
  playAudioItem({
    turnId: el.dataset.turnId || el.dataset.callId || null,
    audioUrl,
    rawUrl: el.dataset.rawUrl || "",
    title: el.dataset.playTitle || "Transmission",
    subtitle: el.dataset.playSub || "",
  });
}

document.addEventListener("click", (e) => {
  // Don't hijack clicks on links, buttons, or active text selections.
  const btn = e.target.closest("[data-play-btn]");
  if (btn) {
    e.preventDefault();
    activatePlayableTarget(btn);
    return;
  }
  const msg = e.target.closest(".sb-msg[data-audio-url]");
  if (msg) {
    if (e.target.closest("a, button")) return;
    const sel = window.getSelection();
    if (sel && sel.toString().trim().length > 0) return;
    activatePlayableTarget(msg);
  }
});

document.addEventListener("keydown", (e) => {
  if (e.key !== "Enter" && e.key !== " ") return;
  const msg = e.target.closest(".sb-msg[data-audio-url]");
  if (!msg || e.target.closest("a, button")) return;
  e.preventDefault();
  activatePlayableTarget(msg);
});

// Client-side sidebar talkgroup filter (#nav-search).
const navSearch = document.getElementById("nav-search");
if (navSearch) {
  navSearch.addEventListener("input", () => {
    const q = navSearch.value.trim().toLowerCase();
    document.querySelectorAll(".sb-ch-link").forEach((link) => {
      const hay = (link.dataset.search || link.textContent || "").toLowerCase();
      link.hidden = q !== "" && !hay.includes(q);
    });
    document.querySelectorAll(".sb-ch-group").forEach((grp) => {
      const visible = grp.querySelector(".sb-ch-link:not([hidden])");
      grp.hidden = !visible;
    });
  });
}

// Mobile chat sidebar drawer toggle.
const chatSidebar = document.getElementById("sidebar");
const chatMenuBtn = document.getElementById("chat-menu-btn");
if (chatSidebar && chatMenuBtn) {
  chatMenuBtn.addEventListener("click", () => {
    const open = chatSidebar.classList.toggle("is-open");
    chatMenuBtn.setAttribute("aria-expanded", String(open));
  });
  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape" && chatSidebar.classList.contains("is-open")) {
      chatSidebar.classList.remove("is-open");
      chatMenuBtn.setAttribute("aria-expanded", "false");
    }
  });
}

// Live SSE connection + bounded in-memory chat store.
const livePill = document.getElementById("live-status");
const chatRoot = document.getElementById("chat-workspace");
const newBanner = document.getElementById("new-messages-banner");

let sse = null;
let refreshTimer = null;
const channelCache = new Map();

function scheduleRefreshChatFeed(tgId) {
  if (refreshTimer) return;
  refreshTimer = setTimeout(() => {
    refreshTimer = null;
    refreshActiveChatFeed(tgId);
  }, 750);
}

function setLiveState(state, label) {
  if (!livePill) return;
  livePill.dataset.state = state;
  const txt = livePill.querySelector(".sb-live-text");
  if (txt) txt.textContent = label;
}

function escapeTextNode(str) {
  return document.createTextNode(str || "");
}

function formatShortTime(iso) {
  try {
    const d = new Date(iso);
    return d.toISOString().slice(11, 19) + " UTC";
  } catch (_) {
    return iso || "";
  }
}

function formatDur(ms) {
  if (!ms || ms <= 0) return "0.0s";
  return (ms / 1000).toFixed(1) + "s";
}

function buildMessageRow(item) {
  if (item.kind === "gap") {
    const li = document.createElement("li");
    li.className = "sb-gap";
    li.dataset.gapId = String(item.item_id);
    const timeEl = document.createElement("time");
    timeEl.dateTime = item.occurred_at;
    timeEl.textContent = formatShortTime(item.occurred_at);
    const label = document.createElement("span");
    label.textContent =
      item.gap_status === "missed_clear"
        ? "Missed clear transmission (outside receiver passband)"
        : "Unrecorded transmission";
    li.append(timeEl, document.createTextNode(" · "), label);
    return li;
  }

  const li = document.createElement("li");
  li.className = "sb-msg";
  li.tabIndex = 0;
  li.dataset.turnId = String(item.item_id);
  li.dataset.callId = item.call_id || "";
  li.dataset.audioUrl = item.audio_url || "";
  li.dataset.rawUrl = item.raw_audio_url || "";
  li.dataset.playTitle = item.speaker_label || "Unknown";
  li.dataset.playSub = `${formatShortTime(item.occurred_at)} · ${formatDur(item.duration_ms)}`;

  if (currentPlayback.turnId && String(currentPlayback.turnId) === String(item.item_id)) {
    li.classList.add("is-playing");
  }

  const icon = document.createElement("div");
  icon.className = "sb-identicon";
  icon.setAttribute("aria-hidden", "true");
  const initials = (item.speaker_label || "?").trim().slice(0, 2).toUpperCase();
  icon.textContent = initials;

  const body = document.createElement("div");
  const head = document.createElement("div");
  head.className = "sb-msg-head";

  if (item.unit_id) {
    const a = document.createElement("a");
    a.className = "sb-msg-speaker";
    a.href = `/chat/speaker/${item.unit_id}`;
    a.textContent = item.speaker_label || item.speaker_id || "Unknown";
    head.append(a);
  } else {
    const sp = document.createElement("span");
    sp.className = "sb-msg-speaker";
    sp.textContent = item.speaker_label || "Unknown";
    head.append(sp);
  }

  const timeEl = document.createElement("time");
  timeEl.className = "sb-msg-time";
  timeEl.dateTime = item.occurred_at;
  timeEl.textContent = formatShortTime(item.occurred_at);
  head.append(timeEl);

  const dur = document.createElement("span");
  dur.className = "sb-msg-dur";
  dur.textContent = formatDur(item.duration_ms);
  head.append(dur);

  if (item.emergency) {
    const em = document.createElement("span");
    em.className = "sb-pill sb-pill--danger";
    em.textContent = "Emergency";
    head.append(em);
  }

  const p = document.createElement("p");
  p.className = "sb-transcript";
  if (item.transcript) {
    p.append(escapeTextNode(item.transcript));
  } else if (item.stt_status === "pending") {
    p.classList.add("sb-muted");
    p.textContent = "Transcribing…";
  } else if (item.stt_status === "error") {
    p.classList.add("sb-muted");
    p.textContent = "Transcription unavailable (audio playable)";
  } else {
    p.classList.add("sb-muted");
    p.textContent = "(No speech detected)";
  }

  body.append(head, p);
  li.append(icon, body);
  return li;
}

async function refreshActiveChatFeed(tgId) {
  const list = document.getElementById("chat-msg-list");
  if (!list || !tgId) return;

  const nearBottom = window.innerHeight + window.scrollY >= document.documentElement.scrollHeight - 120;
  try {
    const resp = await fetch(`/_ui/chat/tg/${encodeURIComponent(tgId)}`, { credentials: "same-origin" });
    if (!resp.ok) return;
    const data = await resp.json();
    const items = data.items || [];

    // Bounded in-memory cache eviction
    channelCache.set(String(tgId), items);
    let total = 0;
    for (const arr of channelCache.values()) total += arr.length;
    if (total > MAX_CACHED_ITEMS) {
      for (const key of channelCache.keys()) {
        if (key !== String(tgId)) {
          channelCache.delete(key);
          break;
        }
      }
    }

    // Patch existing rows by stable identity or append new rows without touching active playback.
    const seenKeys = new Set();
    let addedNew = false;

    for (const item of items) {
      const key = `${item.kind}:${item.item_id}`;
      seenKeys.add(key);
      const sel = item.kind === "gap" ? `.sb-gap[data-gap-id="${item.item_id}"]` : `.sb-msg[data-turn-id="${item.item_id}"]`;
      const existing = list.querySelector(sel);
      const fresh = buildMessageRow(item);
      if (existing) {
        existing.replaceWith(fresh);
      } else {
        list.append(fresh);
        addedNew = true;
      }
    }

    // Remove gap markers that were superseded by correlated recordings.
    list.querySelectorAll(".sb-gap[data-gap-id]").forEach((el) => {
      if (!seenKeys.has(`gap:${el.dataset.gapId}`)) el.remove();
    });

    if (addedNew) {
      if (nearBottom) {
        window.scrollTo({ top: document.documentElement.scrollHeight });
      } else if (newBanner) {
        newBanner.hidden = false;
      }
    }
  } catch (_) {}
}

if (newBanner) {
  newBanner.addEventListener("click", () => {
    window.scrollTo({ top: document.documentElement.scrollHeight, behavior: "smooth" });
    newBanner.hidden = true;
  });
}

function connectSSE(query) {
  if (sse) {
    sse.close();
    sse = null;
  }
  const url = "/_ui/events" + (query || "");
  setLiveState("reconnecting", "Connecting");
  sse = new EventSource(url);

  sse.onopen = () => {
    setLiveState("live", "Live");
  };
  sse.onerror = () => {
    setLiveState("reconnecting", "Reconnecting");
  };
  sse.addEventListener("reset", () => {
    if (chatRoot && chatRoot.dataset.tgId) {
      scheduleRefreshChatFeed(chatRoot.dataset.tgId);
    }
  });
  sse.addEventListener("change", (ev) => {
    try {
      const msg = JSON.parse(ev.data);
      if (chatRoot && chatRoot.dataset.tgId) {
        if (!msg.talkgroup_id || String(msg.talkgroup_id) === String(chatRoot.dataset.tgId)) {
          scheduleRefreshChatFeed(chatRoot.dataset.tgId);
        }
      }
    } catch (_) {}
  });
}

if (livePill) {
  const sseQuery = livePill.dataset.sseQuery || "";
  connectSSE(sseQuery);
  // Slack-style initial scroll to bottom (newest messages) unless paging older history.
  if (chatRoot && chatRoot.dataset.tgId && !new URLSearchParams(window.location.search).has("before")) {
    requestAnimationFrame(() => {
      window.scrollTo({ top: document.documentElement.scrollHeight });
    });
  }
  window.addEventListener("pagehide", () => {
    if (sse) {
      sse.close();
      sse = null;
    }
  });
}

// Operator admin action buttons (retranscribe / recrop)
document.addEventListener("click", async (e) => {
  const btn = e.target.closest("[data-admin-action]");
  if (!btn) return;
  e.preventDefault();
  const action = btn.dataset.adminAction;
  const csrf = btn.dataset.csrf || "";
  const callId = btn.dataset.callId || "";
  const turnId = btn.dataset.turnId || "";
  const form = new URLSearchParams();
  form.set("csrf_token", csrf);
  form.set("action_nonce", crypto.randomUUID ? crypto.randomUUID() : String(Date.now()));
  if (callId) form.set("call_id", callId);
  if (turnId) form.set("turn_id", turnId);

  btn.disabled = true;
  const origText = btn.textContent;
  btn.textContent = "Queued…";
  try {
    const resp = await fetch(`/_ui/actions/${action}`, {
      method: "POST",
      headers: { "Content-Type": "application/x-www-form-urlencoded" },
      body: form.toString(),
      credentials: "same-origin",
    });
    if (!resp.ok) {
      btn.textContent = resp.status === 409 ? "Raw expired" : "Failed";
      btn.disabled = false;
    } else {
      btn.textContent = "Queued";
    }
  } catch (_) {
    btn.textContent = origText;
    btn.disabled = false;
  }
});

// Canvas 2D Coverage stacked bar chart (resolves light-dark() tokens dynamically).
function initCoverageChart() {
  const canvas = document.getElementById("coverage-chart");
  const dataEl = document.getElementById("coverage-chart-data");
  if (!canvas || !dataEl) return;

  let buckets = [];
  try {
    buckets = JSON.parse(dataEl.textContent || "[]") || [];
  } catch (_) {
    return;
  }

  const probe = document.createElement("span");
  probe.className = "sr-only";
  document.body.append(probe);

  function resolveToken(varName, fallback) {
    probe.style.color = `var(${varName}, ${fallback})`;
    return getComputedStyle(probe).color || fallback;
  }

  function render() {
    const rect = canvas.getBoundingClientRect();
    if (rect.width <= 0 || rect.height <= 0) return;
    const dpr = window.devicePixelRatio || 1;
    canvas.width = Math.round(rect.width * dpr);
    canvas.height = Math.round(rect.height * dpr);

    const ctx = canvas.getContext("2d");
    ctx.scale(dpr, dpr);
    const W = rect.width;
    const H = rect.height;

    const bg = resolveToken("--uvy-surface", "#ffffff");
    const border = resolveToken("--uvy-border", "#d0d7de");
    const muted = resolveToken("--uvy-text-muted", "#57606a");
    const cRec = resolveToken("--uvy-chart-1", "#16a34a");
    const cEnc = resolveToken("--uvy-chart-2", "#dc2626");
    const cOob = resolveToken("--uvy-chart-3", "#f25c05");
    const cOther = resolveToken("--uvy-chart-4", "#64748b");

    ctx.fillStyle = bg;
    ctx.fillRect(0, 0, W, H);

    if (buckets.length === 0) {
      ctx.fillStyle = muted;
      ctx.font = "13px ui-monospace, monospace";
      ctx.textAlign = "center";
      ctx.fillText("No RF grant activity in selected window", W / 2, H / 2);
      return;
    }

    const padL = 44;
    const padR = 12;
    const padT = 16;
    const padB = 30;
    const plotW = W - padL - padR;
    const plotH = H - padT - padB;

    let maxVal = 1;
    for (const b of buckets) {
      const sum = (b.recorded || 0) + (b.encrypted || 0) + (b.out_of_band || 0) + (b.other || 0);
      if (sum > maxVal) maxVal = sum;
    }

    // Horizontal grid lines & Y axis labels
    ctx.strokeStyle = border;
    ctx.lineWidth = 1;
    ctx.fillStyle = muted;
    ctx.font = "11px ui-monospace, monospace";
    ctx.textAlign = "right";
    for (let i = 0; i <= 4; i++) {
      const y = padT + (plotH * i) / 4;
      const val = Math.round(maxVal * (1 - i / 4));
      ctx.beginPath();
      ctx.moveTo(padL, y);
      ctx.lineTo(W - padR, y);
      ctx.stroke();
      ctx.fillText(String(val), padL - 6, y + 4);
    }

    const barGap = 2;
    const barW = Math.max(2, plotW / buckets.length - barGap);

    buckets.forEach((b, idx) => {
      const x = padL + idx * (plotW / buckets.length) + barGap / 2;
      let yBottom = padT + plotH;
      const segs = [
        [b.recorded || 0, cRec],
        [b.encrypted || 0, cEnc],
        [b.out_of_band || 0, cOob],
        [b.other || 0, cOther],
      ];
      for (const [val, color] of segs) {
        if (val <= 0) continue;
        const h = (val / maxVal) * plotH;
        ctx.fillStyle = color;
        ctx.fillRect(x, yBottom - h, barW, h);
        yBottom -= h;
      }
    });

    // X axis labels (first, middle, last)
    ctx.fillStyle = muted;
    ctx.textAlign = "center";
    const idxs = [0, Math.floor(buckets.length / 2), buckets.length - 1];
    for (const idx of new Set(idxs)) {
      const x = padL + idx * (plotW / buckets.length) + barW / 2;
      const lbl = (buckets[idx].bucket || "").slice(11, 16) + "Z";
      ctx.fillText(lbl, Math.min(W - 24, Math.max(padL + 20, x)), H - 8);
    }
  }

  render();
  const ro = new ResizeObserver(render);
  ro.observe(canvas);
  const mo = new MutationObserver(render);
  mo.observe(document.documentElement, { attributes: true, attributeFilter: ["data-theme"] });
  matchMedia("(prefers-color-scheme: dark)").addEventListener("change", render);
}

initCoverageChart();
loadPlayerPrefs();
