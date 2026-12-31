// Squelchbeat frameworkless ES module: deterministic RF SVG identicons,
// Slack-style scrollable feed, persistent audio player, throttled SSE, and Canvas 2D charts.

const MAX_CACHED_ITEMS = 1000;
const TIME_FORMAT_COOKIE = "sb-time-format";
const HIDE_ENCRYPTED_COOKIE = "sb-hide-encrypted";
const VALID_TIME_FORMATS = new Set(["local-12", "local-24", "utc"]);

function readCookieValue(name) {
  try {
    const escaped = name.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
    const m = document.cookie.match(new RegExp(`(?:^|; )${escaped}=([^;]*)`));
    return m ? decodeURIComponent(m[1]) : null;
  } catch (_) {
    return null;
  }
}

function writeCookieValue(name, value) {
  try {
    document.cookie =
      name +
      "=" +
      encodeURIComponent(value) +
      "; path=/; max-age=31536000; SameSite=Lax";
  } catch (_) {}
}

function readTimeFormatCookie() {
  const val = readCookieValue(TIME_FORMAT_COOKIE);
  return val && VALID_TIME_FORMATS.has(val) ? val : null;
}

function readTimeFormat() {
  const fromCookie = readTimeFormatCookie();
  if (fromCookie) return fromCookie;
  try {
    const val = localStorage.getItem(TIME_FORMAT_COOKIE);
    if (val && VALID_TIME_FORMATS.has(val)) return val;
  } catch (_) {}
  return "local-12";
}

function writeTimeFormat(value) {
  if (!VALID_TIME_FORMATS.has(value)) return;
  writeCookieValue(TIME_FORMAT_COOKIE, value);
  try {
    localStorage.setItem(TIME_FORMAT_COOKIE, value);
  } catch (_) {}
}

function readHideEncrypted() {
  const fromCookie = readCookieValue(HIDE_ENCRYPTED_COOKIE);
  if (fromCookie !== null) {
    const v = fromCookie.trim().toLowerCase();
    return v !== "0" && v !== "false";
  }
  try {
    const val = localStorage.getItem(HIDE_ENCRYPTED_COOKIE);
    if (val !== null) {
      const v = val.trim().toLowerCase();
      return v !== "0" && v !== "false";
    }
  } catch (_) {}
  return true;
}

function writeHideEncrypted(enabled) {
  const value = enabled ? "1" : "0";
  writeCookieValue(HIDE_ENCRYPTED_COOKIE, value);
  try {
    localStorage.setItem(HIDE_ENCRYPTED_COOKIE, value);
  } catch (_) {}
}

let currentTimeFormat = readTimeFormat();
const timeFormatters = new Map();

function getFormatter(key, options) {
  let fmt = timeFormatters.get(key);
  if (!fmt) {
    fmt = new Intl.DateTimeFormat(undefined, options);
    timeFormatters.set(key, fmt);
  }
  return fmt;
}

function formatUTC(d, kind) {
  const iso = d.toISOString();
  if (kind === "time") return iso.slice(11, 19) + " UTC";
  if (kind === "hm" || kind === "chart-short") return iso.slice(11, 16) + "Z";
  if (kind === "chart-long") return iso.slice(5, 16).replace("T", " ") + "Z";
  return iso.slice(0, 19).replace("T", " ") + " UTC";
}

function formatTimestamp(iso, kind = "datetime", mode = currentTimeFormat) {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  if (mode === "utc") return formatUTC(d, kind);

  const is12 = mode === "local-12";
  const clock = is12 ? { hour12: true } : { hourCycle: "h23" };
  const hourOpt = is12 ? "numeric" : "2-digit";
  const key = `${mode}:${kind}`;

  if (kind === "time") {
    return getFormatter(key, {
      hour: hourOpt,
      minute: "2-digit",
      second: "2-digit",
      ...clock,
    }).format(d);
  }
  if (kind === "hm" || kind === "chart-short") {
    return getFormatter(key, {
      hour: hourOpt,
      minute: "2-digit",
      ...clock,
    }).format(d);
  }
  if (kind === "chart-long") {
    return getFormatter(
      key,
      is12
        ? { month: "short", day: "numeric", hour: "numeric", hour12: true }
        : { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", hourCycle: "h23" },
    ).format(d);
  }
  return getFormatter(key, {
    year: "numeric",
    month: "short",
    day: "numeric",
    hour: hourOpt,
    minute: "2-digit",
    second: "2-digit",
    ...clock,
  }).format(d);
}

function formatTimestampTitle(iso, mode = currentTimeFormat) {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  const utc = formatUTC(d, "datetime");
  if (mode === "utc") return utc;
  const is12 = mode === "local-12";
  const localFull = getFormatter(`title:${mode}`, {
    year: "numeric",
    month: "short",
    day: "numeric",
    hour: is12 ? "numeric" : "2-digit",
    minute: "2-digit",
    second: "2-digit",
    timeZoneName: "short",
    ...(is12 ? { hour12: true } : { hourCycle: "h23" }),
  }).format(d);
  return `${localFull} (${utc})`;
}

function getTimezoneLabel(mode = currentTimeFormat) {
  if (mode === "utc") return "UTC";
  try {
    const parts = getFormatter("tz-short", { timeZoneName: "short" }).formatToParts(new Date());
    const tz = parts.find((p) => p.type === "timeZoneName")?.value;
    return tz || "local time";
  } catch (_) {
    return "local time";
  }
}

function buildPlaySubtitle(playTime, playTimeFormat, playDur, fallback = "") {
  if (!playTime) return fallback;
  const formatted = formatTimestamp(playTime, playTimeFormat || "datetime");
  return playDur ? `${formatted} · ${playDur}` : formatted;
}

function hydrateTimes(scope = document) {
  if (!scope || !scope.querySelectorAll) return;
  scope.querySelectorAll("time[datetime]").forEach((el) => {
    const iso = el.getAttribute("datetime");
    if (!iso) return;
    el.textContent = formatTimestamp(iso, el.dataset.timeFormat || "datetime");
    el.title = formatTimestampTitle(iso);
  });
  scope.querySelectorAll("[data-load-bin]").forEach((el) => {
    const iso = el.dataset.binStart;
    if (!iso) return;
    const formatted = formatTimestamp(iso, "datetime");
    const calls = el.dataset.binCalls || "0";
    el.title = `${formatted} · ${calls} calls`;
    const meter = el.querySelector("meter");
    if (meter) meter.setAttribute("aria-label", `Peak from ${formatted}`);
  });
  const tzLabel = getTimezoneLabel();
  scope.querySelectorAll("[data-tz-name]").forEach((el) => {
    el.textContent = tzLabel;
  });
}

function applyTimeFormat(next, persist = true) {
  if (!VALID_TIME_FORMATS.has(next)) return;
  currentTimeFormat = next;
  if (persist) writeTimeFormat(next);
  const select = document.getElementById("time-format");
  if (select && select.value !== next) select.value = next;
  hydrateTimes(document);
  if (currentPlayback.playTime && playerSub) {
    playerSub.textContent = buildPlaySubtitle(
      currentPlayback.playTime,
      currentPlayback.playTimeFormat,
      currentPlayback.playDur,
      playerSub.textContent,
    );
  }
  window.dispatchEvent(new CustomEvent("sb:timeformat", { detail: { format: next } }));
}

function initTimeFormatControl() {
  window.addEventListener("storage", (event) => {
    if (event.key === TIME_FORMAT_COOKIE && event.newValue && VALID_TIME_FORMATS.has(event.newValue)) {
      applyTimeFormat(event.newValue, false);
    }
  });

  const select = document.getElementById("time-format");
  if (!select) return;
  select.value = currentTimeFormat;
  select.hidden = false;
  select.addEventListener("change", () => {
    applyTimeFormat(select.value, true);
  });
}

function initSettingsPage() {
  const statusEl = document.getElementById("settings-status");
  const previewEl = document.getElementById("settings-time-preview");
  const select = document.getElementById("time-format");
  const hideEnc = document.getElementById("hide-encrypted");
  if (!previewEl && !hideEnc) return;

  let statusTimer = null;
  function flashSaved(msg = "Preferences saved.") {
    if (!statusEl) return;
    statusEl.textContent = msg;
    clearTimeout(statusTimer);
    statusTimer = setTimeout(() => {
      statusEl.textContent = "";
    }, 2500);
  }

  function updatePreview() {
    if (!previewEl) return;
    const nowISO = new Date().toISOString();
    previewEl.setAttribute("datetime", nowISO);
    previewEl.textContent = formatTimestamp(nowISO, "datetime");
    previewEl.title = formatTimestampTitle(nowISO);
  }

  if (previewEl) {
    updatePreview();
    setInterval(updatePreview, 1000);
    window.addEventListener("sb:timeformat", updatePreview);
  }

  if (select) {
    select.addEventListener("change", () => {
      updatePreview();
      flashSaved("Time format saved.");
    });
  }

  if (hideEnc) {
    hideEnc.checked = readHideEncrypted();
    hideEnc.addEventListener("change", () => {
      writeHideEncrypted(hideEnc.checked);
      flashSaved(
        hideEnc.checked
          ? "Encrypted channels will be hidden in Chat."
          : "Encrypted channels will be shown in Chat.",
      );
    });
    window.addEventListener("storage", (event) => {
      if (event.key === HIDE_ENCRYPTED_COOKIE && event.newValue !== null) {
        const v = event.newValue.trim().toLowerCase();
        hideEnc.checked = v !== "0" && v !== "false";
      }
    });
  }
}

const playerDock = document.getElementById("player-dock");
const audioEl = document.getElementById("audio-player");
const playerTitle = document.getElementById("player-title");
const playerSub = document.getElementById("player-sub");
const playerSpeed = document.getElementById("player-speed");
const playerDownload = document.getElementById("player-download");
const playerRawBtn = document.getElementById("player-raw-btn");
const playerCloseBtn = document.getElementById("player-close-btn");
let feedScroll = document.getElementById("feed-scroll");

let currentPlayback = {
  turnId: null,
  audioUrl: "",
  rawUrl: "",
  usingRaw: false,
  playTime: "",
  playTimeFormat: "datetime",
  playDur: "",
};

// Deterministic RF-inspired SVG avatar (oscilloscope wave, propagation rings, spectrum bars, etc.)
function createIdenticonSVG(seedVal, size = 38) {
  const str = String(seedVal || "unknown");
  let h = 2166136261 >>> 0;
  for (let i = 0; i < str.length; i++) {
    h ^= str.charCodeAt(i);
    h = Math.imul(h, 16777619) >>> 0;
  }
  const next = () => {
    h = (Math.imul(h, 1664525) + 1013904223) >>> 0;
    return (h >>> 16) & 0xffff;
  };
  const hue = next() % 360;
  const hue2 = (hue + 90 + (next() % 130)) % 360;
  const fg = `hsl(${hue}, 78%, 62%)`;
  const fg2 = `hsl(${hue2}, 70%, 54%)`;
  const bg = `hsl(${hue}, 34%, 15%)`;
  const border = `hsl(${hue}, 38%, 32%)`;

  const motif = next() % 8;
  let shapes = "";
  if (motif === 0) {
    const cycles = 1.5 + (next() % 3) * 0.5;
    const amp = 6 + (next() % 5);
    const phase = (next() % 628) / 100;
    let d = "";
    for (let x = 4; x <= 32; x += 2) {
      const t = ((x - 4) / 28) * Math.PI * 2 * cycles + phase;
      const env = Math.sin(((x - 4) / 28) * Math.PI);
      const y = (18 - Math.sin(t) * amp * (0.45 + 0.55 * env)).toFixed(1);
      d += x === 4 ? `M${x} ${y}` : ` L${x} ${y}`;
    }
    shapes =
      `<line x1="4" y1="18" x2="32" y2="18" stroke="${border}" stroke-width="1" stroke-dasharray="2 2"/>` +
      `<path d="${d}" fill="none" stroke="${fg}" stroke-width="2.1" stroke-linecap="round" stroke-linejoin="round"/>` +
      `<circle cx="18" cy="18" r="2.2" fill="${fg2}"/>`;
  } else if (motif === 1) {
    const r1 = 5 + (next() % 3);
    const r2 = r1 + 4.5;
    const r3 = r2 + 4.5;
    const ang = ((next() % 360) * Math.PI) / 180;
    const bx = (18 + Math.cos(ang) * r2).toFixed(1);
    const by = (18 + Math.sin(ang) * r2).toFixed(1);
    const dash = next() % 2 === 0 ? 'stroke-dasharray="4 3"' : "";
    shapes =
      `<circle cx="18" cy="18" r="${r3.toFixed(1)}" fill="none" stroke="${border}" stroke-width="1.2" ${dash}/>` +
      `<circle cx="18" cy="18" r="${r2.toFixed(1)}" fill="none" stroke="${fg2}" stroke-width="1.6"/>` +
      `<circle cx="18" cy="18" r="${r1.toFixed(1)}" fill="none" stroke="${fg}" stroke-width="1.8"/>` +
      `<circle cx="18" cy="18" r="2.2" fill="${fg}"/>` +
      `<circle cx="${bx}" cy="${by}" r="2.4" fill="#fff"/>`;
  } else if (motif === 2) {
    const h1 = 6 + (next() % 10);
    const h2 = 10 + (next() % 12);
    const h3 = 14 + (next() % 10);
    const heights = [h1, h2, h3, h2, h1];
    shapes = heights
      .map((bh, idx) => {
        const x = 6 + idx * 5.2;
        const y = (18 - bh / 2).toFixed(1);
        const col = idx === 2 ? fg : fg2;
        return `<rect x="${x.toFixed(1)}" y="${y}" width="3.4" height="${bh}" rx="1.7" fill="${col}"/>`;
      })
      .join("");
  } else if (motif === 3) {
    shapes = `<path d="M18 5L31 28H5Z" fill="${fg2}"/><path d="M18 12v10m0 4v1" stroke="${bg}" stroke-width="3" stroke-linecap="round"/>`;
  } else if (motif === 4) {
    shapes = `<rect x="8" y="9" width="20" height="23" rx="4" fill="${fg}"/><path d="M23 9V3" stroke="${fg2}" stroke-width="3"/><rect x="12" y="13" width="12" height="6" rx="1" fill="${bg}"/><path d="M12 24h12m-12 4h8" stroke="${bg}" stroke-width="2"/>`;
  } else if (motif === 5) {
    shapes = `<path d="M18 4L31 11V25L18 32L5 25V11Z" fill="${fg2}"/><path d="M11 18l5 6 10-13" fill="none" stroke="${bg}" stroke-width="3" stroke-linejoin="round"/>`;
  } else if (motif === 6) {
    shapes = `<path d="M5 5h11v11H5zm15 15h11v11H20z" fill="${fg}"/><circle cx="25" cy="10" r="6" fill="${fg2}"/><path d="M4 30l7-11 6 11Z" fill="${fg2}"/>`;
  } else {
    shapes = `<path d="M20 3L7 21h10l-1 12 13-19H19Z" fill="${fg}"/><circle cx="29" cy="28" r="4" fill="${fg2}"/>`;
  }
  const radius = Math.round(size * (motif % 2 ? 0.22 : 0.12));
  return `<svg width="${size}" height="${size}" viewBox="0 0 36 36" xmlns="http://www.w3.org/2000/svg" style="display:block;border-radius:${radius}px;border:1px solid ${border};background:${bg};">${shapes}</svg>`;
}

function hydrateIdenticons(scope = document) {
  scope.querySelectorAll("[data-identicon-seed]").forEach((el) => {
    if (el.childElementCount > 0) return;
    el.innerHTML = createIdenticonSVG(el.dataset.identiconSeed, 38);
  });
}

function scrollFeedToBottom(smooth = false) {
  if (!feedScroll) return;
  feedScroll.scrollTo({
    top: feedScroll.scrollHeight,
    behavior: smooth ? "smooth" : "auto",
  });
}

function isNearFeedBottom() {
  if (!feedScroll) return true;
  return feedScroll.scrollHeight - feedScroll.scrollTop - feedScroll.clientHeight < 120;
}

function loadPlayerPrefs() {
  try {
    const rate = parseFloat(localStorage.getItem("sb-playback-rate") || "1");
    if (audioEl && [0.85, 1, 1.25].includes(rate)) {
      audioEl.playbackRate = rate;
      if (playerSpeed) playerSpeed.value = String(rate);
    }
  } catch (_) {}
}

export function playAudioItem({ turnId, audioUrl, rawUrl, title, subtitle, playTime, playTimeFormat, playDur }) {
  if (!audioEl || !audioUrl) return;
  currentPlayback = {
    turnId: turnId || null,
    audioUrl,
    rawUrl: rawUrl || "",
    usingRaw: false,
    playTime: playTime || "",
    playTimeFormat: playTimeFormat || "datetime",
    playDur: playDur || "",
  };

  if (playerDock) playerDock.hidden = false;
  if (playerTitle) playerTitle.textContent = title || "Transmission";
  if (playerSub) {
    playerSub.textContent = buildPlaySubtitle(playTime, playTimeFormat, playDur, subtitle || "");
  }
  if (playerDownload) {
    playerDownload.href = audioUrl + (audioUrl.includes("?") ? "&download=1" : "?download=1");
  }
  if (playerRawBtn) {
    playerRawBtn.hidden = !rawUrl;
    playerRawBtn.textContent = "Raw";
    playerRawBtn.setAttribute("aria-pressed", "false");
  }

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
    audioEl.removeAttribute("src");
    audioEl.load();
    currentPlayback.playTime = "";
    currentPlayback.playDur = "";
    if (playerDock.classList.contains("sb-player-dock--fixed")) {
      playerDock.hidden = true;
    } else {
      if (playerTitle) playerTitle.textContent = "Select a recording";
      if (playerSub) playerSub.textContent = "Click any message to listen";
    }
    document.querySelectorAll(".sb-msg.is-playing").forEach((el) => el.classList.remove("is-playing"));
  });
}

function activatePlayableTarget(el) {
  const audioUrl = el.dataset.audioUrl;
  if (!audioUrl) return;
  playAudioItem({
    turnId: el.dataset.turnId || el.dataset.callId || null,
    audioUrl,
    rawUrl: el.dataset.rawUrl || "",
    title: el.dataset.playTitle || "Transmission",
    subtitle: el.dataset.playSub || "",
    playTime: el.dataset.playTime || "",
    playTimeFormat: el.dataset.playTimeFormat || "datetime",
    playDur: el.dataset.playDur || "",
  });
}

document.addEventListener("click", (e) => {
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

// Keep the chosen channel at the same position across server-rendered chat pages.
// Anchor to the link as activity can reorder channels between requests.
// Client-side sidebar talkgroup filter (#nav-search).
const navSearch = document.getElementById("nav-search");
if (navSearch) {
  navSearch.addEventListener("input", () => {
    const q = navSearch.value.trim().toLowerCase();
    let shown = 0;
    document.querySelectorAll(".sb-ch-link").forEach((link) => {
      const hay = (link.dataset.search || link.textContent || "").toLowerCase();
      const match = q === "" || hay.includes(q);
      link.hidden = !match;
      if (match) shown++;
    });
    document.querySelectorAll(".sb-ch-subgroup").forEach((sub) => {
      const visible = sub.querySelector(".sb-ch-link:not([hidden])");
      sub.hidden = !visible;
      if (visible && q !== "") sub.open = true;
    });
    document.querySelectorAll(".sb-ch-group").forEach((grp) => {
      const visible = grp.querySelector(".sb-ch-link:not([hidden])");
      grp.hidden = !visible;
    });
    const empty = document.getElementById("nav-empty");
    if (empty) empty.hidden = shown > 0;
  });
}

// Live SSE connection + bounded in-memory chat store.
let livePill = document.getElementById("live-status");
const chatRoot = document.getElementById("chat-workspace");
let newBanner = document.getElementById("new-messages-banner");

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

function formatShortTime(iso) {
  return formatTimestamp(iso, "time");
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
    timeEl.dataset.timeFormat = "time";
    timeEl.textContent = formatShortTime(item.occurred_at);
    timeEl.title = formatTimestampTitle(item.occurred_at);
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
  li.dataset.playTime = item.occurred_at || "";
  li.dataset.playTimeFormat = "time";
  li.dataset.playDur = formatDur(item.duration_ms);

  if (currentPlayback.turnId && String(currentPlayback.turnId) === String(item.item_id)) {
    li.classList.add("is-playing");
  }

  const avatar = document.createElement("div");
  avatar.className = "sb-avatar";
  avatar.setAttribute("aria-hidden", "true");
  avatar.innerHTML = createIdenticonSVG(item.speaker_id || item.speaker_label || "unknown", 38);

  const body = document.createElement("div");
  body.className = "sb-msg-body";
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
  timeEl.dataset.timeFormat = "time";
  timeEl.textContent = formatShortTime(item.occurred_at);
  timeEl.title = formatTimestampTitle(item.occurred_at);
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
    p.textContent = item.transcript;
  } else if (item.stt_status === "pending") {
    p.classList.add("sb-muted");
    p.textContent = "Transcribing…";
  } else if (item.stt_status === "error") {
    p.classList.add("sb-muted");
    p.textContent = "Transcription unavailable (click to play audio)";
  } else {
    p.classList.add("sb-muted");
    p.textContent = "(Click to play audio)";
  }

  body.append(head, p);
  li.append(avatar, body);
  return li;
}

async function refreshActiveChatFeed(tgId) {
  const list = document.getElementById("chat-msg-list");
  if (!list || !tgId) return;

  const nearBottom = isNearFeedBottom();
  try {
    const resp = await fetch(`/_ui/chat/tg/${encodeURIComponent(tgId)}`, { credentials: "same-origin" });
    if (!resp.ok) return;
    const data = await resp.json();
    if (!list.isConnected) return;
    const items = data.items || [];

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

    list.querySelectorAll(".sb-gap[data-gap-id]").forEach((el) => {
      if (!seenKeys.has(`gap:${el.dataset.gapId}`)) el.remove();
    });

    if (addedNew) {
      if (nearBottom) {
        scrollFeedToBottom(true);
      } else if (newBanner) {
        newBanner.hidden = false;
      }
    }
  } catch (_) {}
}

function bindFeed() {
  feedScroll = document.getElementById("feed-scroll");
  newBanner = document.getElementById("new-messages-banner");
  livePill = document.getElementById("live-status");
  feedScroll?.addEventListener("scroll", () => {
    if (newBanner && isNearFeedBottom()) newBanner.hidden = true;
  });
  newBanner?.addEventListener("click", () => {
    scrollFeedToBottom(true);
    newBanner.hidden = true;
  });
  if (livePill) connectSSE(livePill.dataset.sseQuery || "");
}

if (chatRoot) {
  const main = chatRoot.querySelector(".sb-chat-main");
  const positions = new Map();
  let current = location.href;
  let pending;
  async function showChannel(url, push) {
    pending?.abort();
    const request = pending = new AbortController();
    main.setAttribute("aria-busy", "true");
    try {
      const response = await fetch(url, {signal: request.signal, headers: {"X-Chat-Feed": "1"}});
      if (!response.ok) throw Error(response.status);
      const doc = new DOMParser().parseFromString(await response.text(), "text/html");
      if (request.signal.aborted) return;
      const next = doc.querySelector(".sb-chat-main");
      const dock = document.getElementById("player-dock");
      if (!next || !next.querySelector("#feed-scroll")) throw Error("Missing feed");
      positions.set(current, feedScroll.scrollTop);
      if (push) history.pushState(null, "", url);
      current = url;
      clearTimeout(refreshTimer);
      refreshTimer = null;
      sse?.close();
      sse = null;
      chatRoot.dataset.tgId = doc.getElementById("chat-workspace").dataset.tgId || "";
      document.title = doc.title;
      for (const link of chatRoot.querySelectorAll(".sb-ch-link")) {
        if (link.pathname === location.pathname) link.setAttribute("aria-current", "page");
        else link.removeAttribute("aria-current");
      }
      for (const child of [...main.children]) if (child !== dock) child.remove();
      main.prepend(...next.children);
      hydrateIdenticons(main);
      hydrateTimes(main);
      bindFeed();
      if (positions.has(url)) feedScroll.scrollTop = positions.get(url);
      else if (chatRoot.dataset.tgId && !new URL(url).searchParams.has("before")) scrollFeedToBottom();
    } catch (error) {
      if (!request.signal.aborted) location.assign(url);
    } finally {
      if (!request.signal.aborted) main.removeAttribute("aria-busy");
    }
  }
  chatRoot.addEventListener("click", event => {
    const link = event.target.closest('a[href^="/chat/tg/"],a[href^="/chat/speaker/"]');
    if (!link || event.defaultPrevented || event.button || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
    event.preventDefault();
    const url = new URL(link.href);
    const scope = new URL(current).searchParams;
    for (const key of ["system", "window"]) {
      if (!url.searchParams.has(key) && scope.has(key)) url.searchParams.set(key, scope.get(key));
    }
    showChannel(url.href, url.href !== location.href);
  });
  window.addEventListener("popstate", () => showChannel(location.href, false));
  window.addEventListener("pagehide", () => sse?.close());
  window.addEventListener("pageshow", event => {
    if (event.persisted && livePill) connectSSE(livePill.dataset.sseQuery || "");
  });
  bindFeed();
}

function connectSSE(query) {
  if (sse) {
    sse.close();
    sse = null;
  }
  const url = "/_ui/events" + (query || "");
  setLiveState("reconnecting", "Connecting");
  sse = new EventSource(url);

  sse.onopen = () => setLiveState("live", "Live");
  sse.onerror = () => setLiveState("reconnecting", "Reconnecting");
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

// Operator admin action buttons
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

// Canvas 2D Coverage stacked bar chart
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
    const cRec = resolveToken("--uvy-ok", "#166534");
    const cEnc = resolveToken("--uvy-danger", "#b91c1c");
    const cOob = resolveToken("--uvy-warn", "#854d0e");
    const cOther = resolveToken("--uvy-info", "#1d4ed8");

    ctx.fillStyle = bg;
    ctx.fillRect(0, 0, W, H);

    if (buckets.length === 0) {
      ctx.fillStyle = muted;
      ctx.font = "13px ui-monospace, monospace";
      ctx.textAlign = "center";
      ctx.fillText("No observations in selected window", W / 2, H / 2);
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

    ctx.fillStyle = muted;
    ctx.textAlign = "center";
    const idxs = [0, Math.floor(buckets.length / 2), buckets.length - 1];
    const labelKind = buckets.length > 26 ? "chart-long" : "chart-short";
    for (const idx of new Set(idxs)) {
      const x = padL + idx * (plotW / buckets.length) + barW / 2;
      const lbl = formatTimestamp(buckets[idx].bucket, labelKind);
      ctx.fillText(lbl, Math.min(W - 36, Math.max(padL + 32, x)), H - 8);
    }
  }

  render();
  const ro = new ResizeObserver(render);
  ro.observe(canvas);
  const mo = new MutationObserver(render);
  mo.observe(document.documentElement, { attributes: true, attributeFilter: ["data-theme"] });
  matchMedia("(prefers-color-scheme: dark)").addEventListener("change", render);
  window.addEventListener("sb:timeformat", render);
}

// Bootstrap on load
initTimeFormatControl();
initSettingsPage();
hydrateTimes(document);
hydrateIdenticons(document);
initCoverageChart();
loadPlayerPrefs();

if (feedScroll && chatRoot && chatRoot.dataset.tgId && !new URLSearchParams(window.location.search).has("before")) {
  scrollFeedToBottom(false);
}

// Column controls operate only on the current result page.
function enhanceTable(table) {
  const body = table.tBodies[0];
  if (!body?.rows.length || !table.tHead) return;
  const rows = [...body.rows];
  const headers = [...table.tHead.rows[0].cells];
  const filters = new Map();
  const collator = new Intl.Collator(undefined, {numeric: true, sensitivity: "base"});
  const count = document.createElement("small");
  count.className = "sb-muted";
  count.setAttribute("role", "status");
  table.parentElement.before(count);
  function filterRows() {
    let shown = 0;
    for (const row of rows) {
      row.hidden = [...filters].some(([i, matches]) => !matches(row.cells[i].textContent.trim().toLowerCase()));
      if (!row.hidden) shown++;
    }
    count.textContent = shown + " of " + rows.length + " rows on this page";
  }
  filterRows();
  headers.forEach((th, i) => {
    const label = th.textContent.trim();
    if (["Play", "Actions", "Links"].includes(label)) return;
    const sort = document.createElement("button");
    sort.type = "button";
    sort.textContent = label;
    sort.title = "Sort by " + label;
    sort.className = "sb-sort";
    sort.onclick = () => {
      const asc = th.getAttribute("aria-sort") !== "ascending";
      headers.forEach(h => h.removeAttribute("aria-sort"));
      th.setAttribute("aria-sort", asc ? "ascending" : "descending");
      const key = row => row.cells[i].dataset.sort ?? row.cells[i].textContent.trim();
      rows.sort((a,b) => collator.compare(key(a), key(b)) * (asc ? 1 : -1));
      body.append(...rows);
    };
    const toggle = document.createElement("button");
    toggle.type = "button";
    toggle.setAttribute("aria-label", "Filter " + label);
    toggle.setAttribute("aria-expanded", "false");
    toggle.innerHTML = '<svg width="15" height="15" viewBox="0 0 16 16" fill="none" stroke="currentColor" aria-hidden="true"><path d="M1 2h14L10 8v5l-4 1V8Z"/></svg>';
    const choices = ["Status", "Category", "Group", "Encryption", "Collector", "System", "County"].includes(label);
    const input = document.createElement(choices ? "select" : "input");
    if (choices) {
      input.add(new Option("All", ""));
      const values = new Set(rows.map(row => row.cells[i].textContent.trim()));
      for (const value of [...values].sort(collator.compare)) input.add(new Option(value));
    } else input.type = "search";
    input.hidden = true;
    input.placeholder = label;
    input.setAttribute("aria-label", "Search " + label);
    toggle.onclick = () => {
      input.hidden = !input.hidden;
      toggle.setAttribute("aria-expanded", String(!input.hidden));
      if (input.hidden) {
        input.value = "";
        input.oninput();
      } else input.focus();
    };
    input.oninput = () => {
      const query = input.value.trim().toLowerCase();
      if (query) filters.set(i, value => choices ? value === query : value.includes(query));
      else filters.delete(i);
      filterRows();
    };
    th.replaceChildren(sort, toggle, input);
  });
}
document.querySelectorAll(".workspace .table-wrap > table").forEach(enhanceTable);

// Keep shared News URLs in UTC while editing each endpoint in local time.
const newsForm = document.querySelector(".sb-news-toolbar");
if (newsForm) {
  const { from, through } = newsForm.elements;
  newsForm.querySelectorAll("[data-news-zone]").forEach(el => el.textContent = "(local)");
  for (const input of [from, through]) {
    if (!input.value) continue;
    const date = new Date(input.value + "Z");
    input.value = new Date(date.getTime() - date.getTimezoneOffset() * 60000).toISOString().slice(0, 16);
  }
  function constrainRange() {
    through.min = from.value;
    from.max = through.value;
  }
  constrainRange();
  newsForm.addEventListener("input", constrainRange);
  newsForm.addEventListener("formdata", ({ formData }) => {
    for (const input of [from, through]) {
      if (input.value) formData.set(input.name, new Date(input.value).toISOString().slice(0, 16));
      else formData.delete(input.name);
    }
  });
}
