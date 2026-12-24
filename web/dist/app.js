// μVNC Relay dashboard controller. index.html loads it as an ES module next
// to util.js (pure helpers) and api.js (fetch policy): no bundler, no build
// step (DEC1/DEC15).
import {
  DEVICE_ID_PATTERN,
  MAX_VISIBLE_TOASTS,
  aggregateHistoryBuckets,
  bindErrorSignature,
  escapeHTML,
  filterRows,
  formatBytes,
  formatDuration,
  isLoopbackHost,
  isReverseOnlyMode2,
  isValidDeviceID,
  nextSortState,
  passwordByteLength,
  planToastStack,
  renderRTTBadge,
  shortID,
  sortRows,
  toastKey,
} from './util.js';
import { apiFetch, apiJSON, setUnauthorizedHandler } from './api.js';

// WebSocket resilience tuning (plan D9): reconnect with exponential backoff,
// cap the delay, and flag the feed as stale after a few missed 1 Hz frames.
const WS_BACKOFF_BASE_MS = 1000;
const WS_BACKOFF_MAX_MS = 30000;
const WS_STALE_AFTER_MS = 10000;
const STATUS_POLL_MS = 5000;

// 24 h history chart (plan D2): polled slowly, never pushed over the socket.
const HISTORY_POLL_MS = 60000;
const HISTORY_BUCKET_SECONDS = 360; // six 1-minute buckets per bar
const HISTORY_SLOTS = 240;
const HISTORY_VIEW_WIDTH = 720;
const HISTORY_BASELINE = 136;
const HISTORY_TOP_PAD = 8;

// Log auto-refresh (plan D13).
const LOG_REFRESH_MS = 3000;
const LOG_BOTTOM_THRESHOLD_PX = 24;

// Single source of truth for mutable UI state (finding F50).
const state = {
  ws: null,
  wsReconnectTimer: null,
  wsReconnectAt: 0,
  wsBackoffMs: WS_BACKOFF_BASE_MS,
  wsLastMessageAt: 0,
  wsPaused: false,
  statusPollTimer: null,
  badgeTimer: null,
  authEnabled: false,
  authenticated: false,
  loginBusy: false,
  devices: [],
  devicesLoaded: false,
  devicesError: false,
  statuses: {},
  bindErrors: {},
  bindErrorDismissed: '',
  sessionsSeen: false,
  lastSessions: [],
  historyTimer: null,
  logAutoRefresh: false,
  logRefreshTimer: null,
  logPinned: true,
  deviceFilter: '',
  deviceSort: { key: '', dir: 'asc' },
  sessionFilter: '',
  sessionSort: { key: '', dir: 'asc' },
};

// DOM Elements
const elUptime = document.getElementById('uptime-val');
const elMemory = document.getElementById('memory-val');
const elSessionsCount = document.getElementById('sessions-count-val');
const elRateSummary = document.getElementById('rate-summary-val');
const elRxRate = document.getElementById('stat-rx-rate');
const elTxRate = document.getElementById('stat-tx-rate');
const elRxTotal = document.getElementById('stat-rx-total');
const elTxTotal = document.getElementById('stat-tx-total');
const elActiveStreams = document.getElementById('stat-active-streams');
const elWsBadge = document.getElementById('ws-status-badge');
const elDevicesBadge = document.getElementById('devices-badge-count');
const elSessionsBadge = document.getElementById('sessions-badge-count');
const elDevicesTbody = document.getElementById('devices-tbody');
const elSessionsTbody = document.getElementById('sessions-tbody');
const elLogContent = document.getElementById('log-content');
const elLogViewer = document.getElementById('log-viewer');
const elLogAutoRefresh = document.getElementById('log-auto-refresh');
const elLogRefreshState = document.getElementById('log-refresh-state');
const elHistorySvg = document.getElementById('history-svg');
const elHistoryEmpty = document.getElementById('history-empty');
const elHistoryPeak = document.getElementById('history-peak');
const elDevicesFilter = document.getElementById('devices-filter');
const elSessionsFilter = document.getElementById('sessions-filter');
const elDeviceModal = document.getElementById('device-modal');
const elDeviceForm = document.getElementById('device-form');
const elLoginModal = document.getElementById('login-modal');
const elLoginForm = document.getElementById('login-form');
const elLoginError = document.getElementById('login-error');
const elLoginUsername = document.getElementById('login-username');
const elSetupModal = document.getElementById('setup-modal');
const elSetupForm = document.getElementById('setup-form');
const elSetupError = document.getElementById('setup-error');
const elBtnLogout = document.getElementById('btn-logout');
const elBtnSignin = document.getElementById('btn-signin');
const elBtnAccount = document.getElementById('btn-account');
const elAddDevice = document.getElementById('btn-add-device');
const elResetCounters = document.getElementById('btn-reset-counters');
const elClearLogs = document.getElementById('btn-clear-logs');
const elPasswordModal = document.getElementById('password-modal');
const elPasswordForm = document.getElementById('password-form');
const elPasswordError = document.getElementById('password-error');
const elAuthDisabledBanner = document.getElementById('auth-disabled-banner');
const elAuthBannerTitle = document.getElementById('auth-banner-title');
const elAuthDisabledDetail = document.getElementById('auth-disabled-detail');
const elRelayVersion = document.getElementById('relay-version');
const elArchInfo = document.getElementById('stat-arch-info');
const elGoVersion = document.getElementById('stat-go-version');
const elHeapSys = document.getElementById('stat-heap-sys');
const elHeapSub = document.getElementById('stat-heap-sub');
const elWsClients = document.getElementById('stat-ws-clients');
const elWsSub = document.getElementById('stat-ws-sub');
const elMode2Pending = document.getElementById('stat-mode2-pending');
const elAdmissionRejects = document.getElementById('stat-admission-rejects');
const elAdmissionSub = document.getElementById('stat-admission-sub');
const elSpliceDirections = document.getElementById('stat-splice-directions');
const elSpliceFallbacks = document.getElementById('stat-splice-fallbacks');
const elBindErrorBanner = document.getElementById('bind-error-banner');
const elBindErrorDetail = document.getElementById('bind-error-detail');
const elBindErrorDismiss = document.getElementById('bind-error-dismiss');

// Every long-lived timer is registered here so the 401 policy (and logout)
// clears all of them exactly once (plan D3). Toast timers stay unmanaged on
// purpose: they remove their own DOM node shortly after firing. Any future
// timer (e.g. the D13 log refresh) must use these helpers to inherit the
// same cleanup.
const timers = new Set();

function managedTimeout(fn, ms) {
  const id = setTimeout(() => {
    timers.delete(id);
    fn();
  }, ms);
  timers.add(id);
  return id;
}

function managedInterval(fn, ms) {
  const id = setInterval(fn, ms);
  timers.add(id);
  return id;
}

function clearManagedTimer(id) {
  if (id === null || id === undefined) return;
  clearTimeout(id);
  clearInterval(id);
  timers.delete(id);
}

function clearAllTimers() {
  for (const id of timers) {
    clearTimeout(id);
    clearInterval(id);
  }
  timers.clear();
}

// Telemetry badge (plan D9): it starts as "Connecting" and always reflects the
// socket state - live with the age of the last frame, stale when frames stop,
// reconnecting with a countdown, or paused while signed out / tab hidden.
function setWsBadge(text, kind) {
  if (!elWsBadge) return;
  elWsBadge.textContent = text;
  elWsBadge.className = `status-indicator ${kind}`;
}

function updateWsBadge() {
  if (!elWsBadge) return;
  if (state.ws && state.ws.readyState === WebSocket.OPEN) {
    const ageMs = Math.max(0, Date.now() - state.wsLastMessageAt);
    const ageSec = Math.floor(ageMs / 1000);
    if (ageMs > WS_STALE_AFTER_MS) {
      setWsBadge(`⚠ Stale · ${ageSec}s`, 'stale');
    } else {
      setWsBadge(`● Live · ${ageSec}s`, 'live');
    }
    return;
  }
  if (state.wsPaused) {
    setWsBadge('○ Signed out', 'connecting');
    return;
  }
  if (document.hidden) {
    setWsBadge('⏸ Paused (tab hidden)', 'connecting');
    return;
  }
  if (state.wsReconnectAt) {
    const waitSec = Math.max(0, Math.ceil((state.wsReconnectAt - Date.now()) / 1000));
    setWsBadge(`○ Reconnecting in ${waitSec}s`, 'stale');
    return;
  }
  setWsBadge('○ Connecting…', 'connecting');
}

function startBadgeTicker() {
  if (state.badgeTimer) return;
  state.badgeTimer = managedInterval(updateWsBadge, 1000);
}

// closeWebSocket detaches the current socket first so its onclose handler
// cannot clear the badge or schedule a reconnect for a socket we abandoned.
function closeWebSocket() {
  const ws = state.ws;
  state.ws = null;
  if (!ws) return;
  try { ws.close(); } catch (_) {}
}

function stopDashboardTimers() {
  clearAllTimers();
  state.wsReconnectTimer = null;
  state.wsReconnectAt = 0;
  state.statusPollTimer = null;
  state.badgeTimer = null;
  state.historyTimer = null;
  state.logRefreshTimer = null;
}

// --- Accessible modal manager (plan D7) -----------------------------------
// Every modal is role="dialog" aria-modal="true" (index.html). Opening traps
// Tab inside the dialog, Escape closes dismissible dialogs, and focus returns
// to the element that opened it. Setup is a required gate (never dismissible);
// login is dismissible because the header keeps a "Sign In" button to reopen
// it, and device/password are ordinary dismissible dialogs.
const modalStack = [];

function isModalOpen(el) {
  // Class-based hiding (R-D05) means the inline display property is empty
  // until the modal is opened, so inspect the computed style instead.
  return !!el && getComputedStyle(el).display !== 'none';
}

function modalDialog(el) {
  return el ? el.querySelector('.modal-dialog') : null;
}

const FOCUSABLE_SELECTOR = [
  'a[href]',
  'button:not([disabled])',
  'input:not([disabled]):not([type="hidden"])',
  'select:not([disabled])',
  'textarea:not([disabled])',
  '[tabindex]:not([tabindex="-1"])',
].join(',');

function focusableIn(container) {
  if (!container) return [];
  return [...container.querySelectorAll(FOCUSABLE_SELECTOR)].filter(
    (node) => node.getClientRects().length > 0
  );
}

function isVisible(el) {
  return !!el && el.getClientRects().length > 0;
}

function focusFirst(container) {
  const target = focusableIn(container)[0] || container;
  if (target) target.focus();
}

function openModal(el, options = {}) {
  if (!el || isModalOpen(el)) return;
  modalStack.push({
    el,
    dismissible: options.dismissible !== false,
    opener: options.opener || document.activeElement,
  });
  el.style.display = 'flex';
  const initial = options.initialFocus;
  if (initial && typeof initial.focus === 'function') initial.focus();
  else focusFirst(modalDialog(el));
}

function closeModal(el) {
  if (!el) return;
  if (!isModalOpen(el)) {
    el.style.display = 'none';
    return;
  }
  const index = modalStack.findIndex((entry) => entry.el === el);
  const entry = index >= 0 ? modalStack.splice(index, 1)[0] : null;
  el.style.display = 'none';
  const top = modalStack[modalStack.length - 1];
  if (top) {
    focusFirst(modalDialog(top.el));
    return;
  }
  let opener = entry ? entry.opener : null;
  if (
    !opener ||
    opener === document.body ||
    opener === document.documentElement ||
    !isVisible(opener) ||
    opener.disabled ||
    typeof opener.focus !== 'function'
  ) {
    opener = isVisible(elBtnSignin) ? elBtnSignin : null;
  }
  if (opener) opener.focus();
}

document.addEventListener('keydown', (event) => {
  const top = modalStack[modalStack.length - 1];
  if (!top) return;
  if (event.key === 'Escape') {
    if (top.dismissible) {
      event.preventDefault();
      closeModal(top.el);
    }
    return;
  }
  if (event.key !== 'Tab') return;
  const dialog = modalDialog(top.el);
  const focusables = focusableIn(dialog);
  if (focusables.length === 0) {
    event.preventDefault();
    if (dialog) dialog.focus();
    return;
  }
  const first = focusables[0];
  const last = focusables[focusables.length - 1];
  const active = document.activeElement;
  const inside = !!dialog && dialog.contains(active);
  if (event.shiftKey) {
    if (!inside || active === first) {
      event.preventDefault();
      last.focus();
    }
  } else if (!inside || active === last) {
    event.preventDefault();
    first.focus();
  }
});

function showLoginModal(message) {
  closeModal(elSetupModal);
  openModal(elLoginModal, { initialFocus: elLoginUsername });
  if (elLoginError) {
    // No message means a plain Sign In / ESC-dismissed reopen: drop any stale
    // text from a previous 401 or failed attempt instead of showing it again.
    if (message) {
      elLoginError.textContent = message;
      elLoginError.style.display = 'block';
    } else {
      elLoginError.textContent = '';
      elLoginError.style.display = 'none';
    }
  }
  if (elLoginUsername) elLoginUsername.focus();
}

if (elBtnSignin) elBtnSignin.addEventListener('click', () => showLoginModal());

// One 401 policy for every API call (plan D3): pause the telemetry socket,
// clear every timer, ask for credentials again and let the login success path
// restart the dashboard exactly once. Safe to run repeatedly: parallel
// requests can each get a 401.
setUnauthorizedHandler(() => {
  state.wsPaused = true;
  state.authenticated = false;
  state.devicesLoaded = false;
  state.devicesError = false;
  state.sessionsSeen = false;
  stopDashboardTimers();
  closeWebSocket();
  closeModal(elDeviceModal);
  closePasswordModal();
  resetLogAutoRefresh();
  applyAuthState();
  showLoginModal('Your session expired. Sign in again.');
  updateWsBadge();
});

// Authentication-disabled posture: warn in the UI, and warn harder when the
// dashboard is reachable from the network rather than loopback (plan B4b).
// With auth enabled, warn about credentials crossing a cleartext
// non-loopback link (F28), mirroring config.EvaluateWebUIExposure.
function updateAuthPosture(authEnabled, secureCookies) {
  if (!elAuthDisabledBanner) return;
  const loopback = isLoopbackHost(window.location.hostname);
  if (authEnabled) {
    if (!loopback && !secureCookies) {
      elAuthDisabledBanner.style.display = 'block';
      elAuthDisabledBanner.className = 'banner danger';
      if (elAuthBannerTitle) elAuthBannerTitle.textContent = 'Credentials are sent in cleartext.';
      if (elAuthDisabledDetail) {
        elAuthDisabledDetail.textContent =
          'This dashboard is reachable from the network over plain HTTP. ' +
          'Enable security.secure_cookies and serve the WebUI over HTTPS.';
      }
      return;
    }
    elAuthDisabledBanner.style.display = 'none';
    return;
  }
  elAuthDisabledBanner.style.display = 'block';
  if (elAuthBannerTitle) elAuthBannerTitle.textContent = 'Authentication is disabled.';
  if (loopback) {
    elAuthDisabledBanner.className = 'banner warning';
    if (elAuthDisabledDetail) {
      elAuthDisabledDetail.textContent = 'Anyone who can reach this port has full control of the relay.';
    }
  } else {
    elAuthDisabledBanner.className = 'banner danger';
    if (elAuthDisabledDetail) {
      elAuthDisabledDetail.textContent =
        'This dashboard is reachable from the network and every client has full control. ' +
        'Enable security.auth_enabled or restrict access_control.allowed_subnets.';
    }
  }
}

// Floating Toast Notifications (plan D12): at most MAX_VISIBLE_TOASTS are
// visible and identical message+type pairs collapse into one toast with a
// counter instead of stacking DOM nodes. The container is an aria-live region
// so screen readers announce new text without moving focus (plan D7).
const TOAST_TTL_MS = 4000;
const TOAST_FADE_MS = 300;
let toastEntries = []; // oldest first: { key, count, message, type, node }
const toastTimers = new Map(); // toast node -> pending timeout id

function ensureToastContainer() {
  let container = document.getElementById('toast-container');
  if (!container) {
    container = document.createElement('div');
    container.id = 'toast-container';
    container.className = 'toast-container';
    container.setAttribute('aria-live', 'polite');
    container.setAttribute('aria-atomic', 'false');
    document.body.appendChild(container);
  }
  return container;
}

function renderToastText(entry) {
  if (!entry.node) return;
  entry.node.classList.remove('toast-fadeout');
  const count = entry.count > 1 ? ` (×${entry.count})` : '';
  entry.node.innerHTML = `<span>${escapeHTML(entry.message)}${count}</span>`;
}

function removeToastNode(node) {
  if (!node) return;
  const timer = toastTimers.get(node);
  if (timer) clearTimeout(timer);
  toastTimers.delete(node);
  if (node.parentNode) node.parentNode.removeChild(node);
  toastEntries = toastEntries.filter((entry) => entry.node !== node);
}

function scheduleToastRemoval(entry) {
  const previous = toastTimers.get(entry.node);
  if (previous) clearTimeout(previous);
  const fade = setTimeout(() => {
    entry.node.classList.add('toast-fadeout');
    const gone = setTimeout(() => removeToastNode(entry.node), TOAST_FADE_MS);
    toastTimers.set(entry.node, gone);
  }, TOAST_TTL_MS);
  toastTimers.set(entry.node, fade);
}

function showToast(message, type = 'success') {
  const container = ensureToastContainer();
  const plan = planToastStack(toastEntries, {
    key: toastKey(message, type),
    message,
    type,
  });
  toastEntries = plan.entries;
  const entry = plan.target;
  if (plan.duplicate) {
    renderToastText(entry);
    scheduleToastRemoval(entry);
    return;
  }
  if (plan.evicted) removeToastNode(plan.evicted.node);
  const toast = document.createElement('div');
  toast.className = `toast ${type}`;
  entry.node = toast;
  container.appendChild(toast);
  renderToastText(entry);
  scheduleToastRemoval(entry);
}

// Create the live region up front: a region added together with its first
// message is not reliably announced by screen readers.
ensureToastContainer();

// --- Request feedback helpers (plan D4) ------------------------------------

// withButtonBusy owns one in-flight request: the button is disabled with a
// spinner label, a second click is ignored, and the original label/state is
// restored in finally - including when the request fails.
async function withButtonBusy(btn, busyText, fn) {
  if (!btn || btn.disabled) return undefined;
  const originalText = btn.textContent;
  btn.disabled = true;
  btn.setAttribute('aria-busy', 'true');
  btn.classList.add('btn-loading');
  if (busyText) btn.textContent = busyText;
  try {
    return await fn();
  } finally {
    // A 401 during the request runs the unauthorized handler, which calls
    // applyAuthState() and disables this button (D3/D11). Only re-enable it
    // while the user is still authorized; otherwise re-apply the auth state
    // so the button cannot contradict the signed-out UI.
    if (state.authEnabled && !state.authenticated) {
      applyAuthState();
    } else {
      btn.disabled = false;
    }
    btn.removeAttribute('aria-busy');
    btn.classList.remove('btn-loading');
    if (busyText) btn.textContent = originalText;
  }
}

// readApiError extracts the JSON error envelope; text/plain bodies (proxies,
// old endpoints) fall back to text, then to the HTTP status.
async function readApiError(res, fallback) {
  let message = '';
  try {
    const data = await res.clone().json();
    if (data && typeof data.error === 'string') message = data.error;
  } catch (_) {
    try { message = (await res.text()).trim(); } catch (_) {}
  }
  if (!message) message = fallback || `Request failed (HTTP ${res.status})`;
  return message;
}

// D11: privileged controls follow the auth state. Mutating buttons are
// disabled (not hidden) so their existence stays discoverable; session
// controls are hidden when there is no session.
function setMutationEnabled(el, enabled, reason) {
  if (!el) return;
  if (el.dataset.defaultTitle === undefined) el.dataset.defaultTitle = el.title || '';
  el.disabled = !enabled;
  el.setAttribute('aria-disabled', enabled ? 'false' : 'true');
  el.title = enabled ? el.dataset.defaultTitle : reason;
}

function applyAuthState() {
  const canMutate = !state.authEnabled || state.authenticated;
  if (elBtnLogout) elBtnLogout.style.display = state.authenticated ? 'inline-flex' : 'none';
  if (elBtnAccount) elBtnAccount.style.display = state.authenticated ? 'inline-flex' : 'none';
  if (elBtnSignin) elBtnSignin.style.display = state.authEnabled && !state.authenticated ? 'inline-flex' : 'none';
  setMutationEnabled(elAddDevice, canMutate, 'Sign in to manage targets');
  setMutationEnabled(elResetCounters, canMutate, 'Sign in to reset meters');
  setMutationEnabled(elClearLogs, canMutate, 'Sign in to clear logs');
  if (!canMutate) renderSignedOutTables();
}

// Auth & Initial Setup Handling
async function checkAuth() {
  try {
    const res = await apiFetch('/api/v1/auth/status');
    if (res.ok) {
      const data = await res.json();
      state.authEnabled = !!data.auth_enabled;
      state.authenticated = state.authEnabled && !!data.authenticated;

      if (data.auth_broken) {
        state.authenticated = false;
        closeModal(elSetupModal);
        openModal(elLoginModal, { initialFocus: elLoginUsername });
        if (elLoginError) {
          elLoginError.textContent = 'auth.json exists but is invalid. Delete it and restart the relay to reset credentials.';
          elLoginError.style.display = 'block';
        }
        applyAuthState();
        return false;
      }

      if (data.setup_required) {
        state.authenticated = false;
        closeModal(elLoginModal);
        openModal(elSetupModal, {
          dismissible: false,
          initialFocus: document.getElementById('setup-token'),
        });
        applyAuthState();
        return false;
      }

      closeModal(elSetupModal);

      updateAuthPosture(data.auth_enabled, data.secure_cookies);
      applyAuthState();
      if (state.authEnabled && !state.authenticated) {
        openModal(elLoginModal, { initialFocus: elLoginUsername });
        return false;
      }
      closeModal(elLoginModal);
      return true;
    }
  } catch (e) {
    console.warn('Auth check failed:', e);
  }
  return true;
}

// First-Run Initial Setup Form
if (elSetupForm) {
  elSetupForm.addEventListener('submit', async (e) => {
    e.preventDefault();
    if (elSetupError) elSetupError.style.display = 'none';

    const setupToken = document.getElementById('setup-token').value.trim();
    const user = document.getElementById('setup-username').value.trim();
    const pass = document.getElementById('setup-password').value;
    const confirmPass = document.getElementById('setup-password-confirm').value;

    if (!setupToken) {
      showSetupError('The one-time setup token is required. Read it from the journalctl output, or from the terminal output of a foreground run.');
      return;
    }
    if (!user) {
      showSetupError('Username is required');
      return;
    }
    if (passwordByteLength(pass) < 10) {
      showSetupError('Password must be at least 10 bytes');
      return;
    }
    if (passwordByteLength(pass) > 72) {
      showSetupError('Password must be at most 72 bytes');
      return;
    }
    if (pass !== confirmPass) {
      showSetupError('Passwords do not match');
      return;
    }

    try {
      const res = await apiJSON('/api/v1/auth/setup', {
        method: 'POST',
        body: { username: user, password: pass, setup_token: setupToken },
      });
      if (res.ok) {
        state.authenticated = true;
        applyAuthState();
        // The token and chosen password are one-time secrets: clear them
        // from the form instead of leaving them in the (now closed) inputs.
        elSetupForm.reset();
        closeModal(elSetupModal);
        startDashboard();
      } else {
        const errData = await res.json().catch(() => ({}));
        showSetupError(errData.error || 'Setup failed');
      }
    } catch (err) {
      showSetupError(`Network error: ${err.message}`);
    }
  });
}

function showSetupError(msg) {
  if (elSetupError) {
    elSetupError.textContent = msg;
    elSetupError.style.display = 'block';
  }
}

if (elLoginForm) {
  elLoginForm.addEventListener('submit', async (e) => {
    e.preventDefault();
    if (state.loginBusy) return;
    if (elLoginError) elLoginError.style.display = 'none';
    const user = document.getElementById('login-username').value;
    const pass = document.getElementById('login-password').value;
    const submit = elLoginForm.querySelector('button[type="submit"]');

    state.loginBusy = true;
    if (submit) submit.disabled = true;
    try {
      const res = await apiJSON('/api/v1/login', {
        method: 'POST',
        body: { username: user, password: pass },
      });
      if (res.ok) {
        const passInput = document.getElementById('login-password');
        if (passInput) passInput.value = '';
        state.authenticated = true;
        applyAuthState();
        closeModal(elLoginModal);
        startDashboard();
      } else {
        const errData = await res.json().catch(() => ({}));
        if (elLoginError) {
          elLoginError.textContent = errData.error || (res.status === 429 ? 'Too many failed attempts. Account temporarily locked.' : 'Invalid username or password');
          elLoginError.style.display = 'block';
        }
      }
    } catch (err) {
      if (elLoginError) {
        elLoginError.textContent = 'Network error during sign in';
        elLoginError.style.display = 'block';
      }
    } finally {
      state.loginBusy = false;
      if (submit) submit.disabled = false;
    }
  });
}

if (elBtnLogout) {
  elBtnLogout.addEventListener('click', async () => {
    elBtnLogout.disabled = true;
    try {
      await apiFetch('/api/v1/logout', { method: 'POST' });
    } catch (_) {
      // Reload below re-establishes the signed-out state either way.
    }
    window.location.reload();
  });
}

// Account / Change Password Modal (plan B5)
function closePasswordModal() {
  closeModal(elPasswordModal);
  if (elPasswordForm) elPasswordForm.reset();
  if (elPasswordError) elPasswordError.style.display = 'none';
}

if (elBtnAccount) {
  elBtnAccount.addEventListener('click', () => {
    openModal(elPasswordModal, { initialFocus: document.getElementById('password-current') });
  });
}
const btnPasswordClose = document.getElementById('password-modal-close');
if (btnPasswordClose) btnPasswordClose.onclick = closePasswordModal;
const btnPasswordCancel = document.getElementById('password-cancel');
if (btnPasswordCancel) btnPasswordCancel.onclick = closePasswordModal;

if (elPasswordForm) {
  elPasswordForm.addEventListener('submit', async (e) => {
    e.preventDefault();
    if (elPasswordError) elPasswordError.style.display = 'none';

    const current = document.getElementById('password-current').value;
    const next = document.getElementById('password-new').value;
    const confirm = document.getElementById('password-confirm').value;

    if (passwordByteLength(next) < 10) {
      showPasswordError('New password must be at least 10 bytes');
      return;
    }
    if (passwordByteLength(next) > 72) {
      showPasswordError('New password must be at most 72 bytes');
      return;
    }
    if (next !== confirm) {
      showPasswordError('New passwords do not match');
      return;
    }

    const submit = document.getElementById('password-submit');
    if (submit) submit.disabled = true;
    try {
      const res = await apiJSON('/api/v1/auth/password', {
        method: 'POST',
        body: { current_password: current, new_password: next },
      });
      const data = await res.json().catch(() => ({}));
      if (res.ok) {
        closePasswordModal();
        showToast(`✓ Password updated${data.revoked_sessions ? `; ${data.revoked_sessions} other session(s) signed out` : ''}`, 'success');
      } else {
        showPasswordError(data.error || 'Password change failed');
      }
    } catch (err) {
      showPasswordError(`Network error: ${err.message}`);
    } finally {
      if (submit) submit.disabled = false;
    }
  });
}

function showPasswordError(msg) {
  if (elPasswordError) {
    elPasswordError.textContent = msg;
    elPasswordError.style.display = 'block';
  }
}

// WebSocket Telemetry Connection (plan D9). Reconnects use exponential
// backoff capped at WS_BACKOFF_MAX_MS and are suppressed while the tab is
// hidden or the user is signed out; a silent socket is reported as stale.
function initWebSocket() {
  if (state.wsPaused) return;
  if (state.ws && (state.ws.readyState === WebSocket.CONNECTING || state.ws.readyState === WebSocket.OPEN)) {
    return;
  }
  clearManagedTimer(state.wsReconnectTimer);
  state.wsReconnectTimer = null;
  state.wsReconnectAt = 0;
  closeWebSocket();

  const protocol = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
  const wsUrl = `${protocol}//${window.location.host}/api/v1/ws/telemetry`;
  let ws;
  try {
    ws = new WebSocket(wsUrl);
  } catch (err) {
    console.error('Could not open telemetry socket:', err);
    scheduleWsReconnect();
    updateWsBadge();
    return;
  }
  state.ws = ws;

  ws.onopen = () => {
    if (state.ws !== ws) return;
    state.wsBackoffMs = WS_BACKOFF_BASE_MS;
    state.wsLastMessageAt = Date.now();
    updateWsBadge();
  };

  ws.onmessage = (event) => {
    if (state.ws !== ws) return;
    state.wsLastMessageAt = Date.now();
    try {
      const payload = JSON.parse(event.data);
      handleTelemetryUpdate(payload);
    } catch (err) {
      console.error('Failed to parse telemetry frame:', err);
    }
  };

  ws.onclose = () => {
    // A close from a socket that a newer connection already replaced must
    // not clear the badge or schedule another reconnect.
    if (state.ws !== ws) return;
    state.ws = null;
    scheduleWsReconnect();
    updateWsBadge();
  };

  ws.onerror = () => {
    try { ws.close(); } catch (_) {}
  };

  updateWsBadge();
}

function scheduleWsReconnect() {
  if (state.wsPaused || document.hidden) return;
  const delay = state.wsBackoffMs;
  state.wsBackoffMs = Math.min(state.wsBackoffMs * 2, WS_BACKOFF_MAX_MS);
  state.wsReconnectAt = Date.now() + delay;
  state.wsReconnectTimer = managedTimeout(() => {
    state.wsReconnectTimer = null;
    state.wsReconnectAt = 0;
    initWebSocket();
  }, delay);
}

// Hidden tabs pause reconnect attempts (and the 5 s fallback poll); the open
// socket itself is kept so telemetry is not interrupted. Becoming visible
// reconnects immediately instead of waiting out the backoff.
document.addEventListener('visibilitychange', () => {
  if (document.hidden) {
    if (state.wsReconnectTimer) {
      clearManagedTimer(state.wsReconnectTimer);
      state.wsReconnectTimer = null;
      state.wsReconnectAt = 0;
    }
  } else if (!state.wsPaused && !state.ws) {
    initWebSocket();
  }
  updateWsBadge();
});

// --- Metrics rendering (plans D1/D10) --------------------------------------
// One renderer for every metrics frame: the 1 Hz WebSocket payload
// (handleTelemetryUpdate) and the REST fallback (/api/v1/metrics at startup and
// while the socket is down) both call applyMetrics, so the header and the
// subsystem gauges can never disagree.

// applyRuntimeInfo renders the build/runtime identity (D1): version in the
// header, arch/os and Go version in the hardware stat box. Until the first
// frame the placeholders stay "unknown".
function applyRuntimeInfo(m) {
  if (elRelayVersion) elRelayVersion.textContent = m.version || 'unknown';
  if (elArchInfo) elArchInfo.textContent = `${m.arch || 'unknown'} / ${m.os || 'unknown'}`;
  if (elGoVersion) {
    // runtime.Version() already yields "go1.x", so render it as-is instead of
    // prefixing another "Go " ("Go go1.26.10").
    elGoVersion.textContent = `${m.go_version || 'go unknown'} · < 35 MB strict budget`;
  }
}

function applyMetrics(m) {
  if (!m) return;
  applyRuntimeInfo(m);

  if (elUptime) elUptime.textContent = formatDuration(m.uptime_seconds);
  if (elMemory) elMemory.textContent = `${(m.memory_rss_mb || 0).toFixed(1)} MB`;
  if (elRxRate) elRxRate.textContent = `${formatBytes(m.total_rx_bytes_sec)}/s`;
  if (elTxRate) elTxRate.textContent = `${formatBytes(m.total_tx_bytes_sec)}/s`;
  if (elRxTotal) elRxTotal.textContent = `Total: ${formatBytes(m.total_cumulative_rx)}`;
  if (elTxTotal) elTxTotal.textContent = `Total: ${formatBytes(m.total_cumulative_tx)}`;
  if (elRateSummary) {
    elRateSummary.textContent = `RX: ${formatBytes(m.total_rx_bytes_sec)}/s | TX: ${formatBytes(m.total_tx_bytes_sec)}/s`;
  }

  // D10 subsystem gauges.
  if (elHeapSys) {
    elHeapSys.textContent = Number.isFinite(m.heap_sys_mb) ? `${m.heap_sys_mb.toFixed(1)} MB` : '-';
  }
  if (elHeapSub) {
    elHeapSub.textContent = `alloc ${(m.heap_alloc_mb || 0).toFixed(1)} MB · ${m.goroutines ?? 0} goroutines`;
  }

  const pending = m.mode2_pending || {};
  if (elMode2Pending) {
    elMode2Pending.textContent = `${pending.server ?? 0} / ${pending.viewer ?? 0}`;
  }

  if (elWsClients) {
    elWsClients.textContent = `${m.ws_clients ?? 0} / ${m.ws_max_clients ?? 0}`;
  }
  if (elWsSub) {
    const wsRejects =
      (m.ws_origin_rejections || 0) +
      (m.ws_version_rejections || 0) +
      (m.ws_ip_rejections || 0) +
      (m.ws_oversized_dropped || 0);
    elWsSub.textContent = `evictions ${m.ws_evictions ?? 0} · rejects ${wsRejects}`;
  }

  const admission = m.admission || {};
  const admissionTotal =
    (admission.rejected_global || 0) +
    (admission.rejected_per_device || 0) +
    (admission.rejected_handshake || 0) +
    (admission.rejected_ws || 0);
  if (elAdmissionRejects) elAdmissionRejects.textContent = String(admissionTotal);
  if (elAdmissionSub) {
    elAdmissionSub.textContent =
      `global ${admission.rejected_global ?? 0} · dev ${admission.rejected_per_device ?? 0}` +
      ` · hs ${admission.rejected_handshake ?? 0} · ws ${admission.rejected_ws ?? 0}`;
  }

  if (elSpliceDirections) elSpliceDirections.textContent = String(m.splice_directions_total ?? 0);
  if (elSpliceFallbacks) elSpliceFallbacks.textContent = `fallbacks ${m.splice_fallbacks_total ?? 0}`;
}

// fetchMetricsSnapshot is the REST fallback for the metrics payload: used once
// at startup and by the 5 s status poll while the telemetry socket is down.
async function fetchMetricsSnapshot() {
  try {
    const res = await apiFetch('/api/v1/metrics');
    if (!res.ok) return; // a 401 already ran the global session-expiry policy
    applyMetrics(await res.json());
  } catch (err) {
    console.warn('Failed to fetch metrics:', err);
  }
}

// Bind-error banner (D10): bind_errors maps device ID -> listener error. A
// dismissal is remembered by signature so the same error stays quiet, while a
// new or changed error raises the banner again.
function renderBindErrors(errors) {
  if (!elBindErrorDetail) return;
  elBindErrorDetail.innerHTML = Object.entries(errors || {})
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([id, message]) => `<div><code>${escapeHTML(id)}</code>: ${escapeHTML(message)}</div>`)
    .join('');
}

function updateBindErrorBanner() {
  const errors = state.bindErrors || {};
  const signature = bindErrorSignature(errors);
  if (!signature) {
    if (elBindErrorBanner) elBindErrorBanner.hidden = true;
    state.bindErrorDismissed = '';
    return;
  }
  if (signature === state.bindErrorDismissed) return;
  renderBindErrors(errors);
  if (elBindErrorBanner) elBindErrorBanner.hidden = false;
}

if (elBindErrorDismiss) {
  elBindErrorDismiss.addEventListener('click', () => {
    state.bindErrorDismissed = bindErrorSignature(state.bindErrors);
    if (elBindErrorBanner) elBindErrorBanner.hidden = true;
  });
}

function handleTelemetryUpdate(data) {
  if (data.metrics) applyMetrics(data.metrics);

  if (data.sessions !== undefined) {
    state.sessionsSeen = true;
    renderSessionsTable(data.sessions);
  }

  if (data.bind_errors !== undefined) {
    state.bindErrors = data.bind_errors || {};
    updateBindErrorBanner();
  }

  if (data.device_statuses || data.bind_errors !== undefined) {
    if (data.device_statuses) {
      state.statuses = data.device_statuses;
    }
    renderDevicesTable();
  }
}

// --- 24 h bandwidth chart (plan D2) ----------------------------------------

async function fetchHistory() {
  try {
    const res = await apiFetch('/api/v1/metrics/history');
    if (!res.ok) return; // a 401 already ran the global session-expiry policy
    renderHistoryChart(await res.json());
  } catch (err) {
    console.warn('Failed to fetch bandwidth history:', err);
  }
}

// renderHistoryChart draws the whole 24 h window as one SVG with two paths:
// one subpath per non-empty bar for RX and one for TX (stacked on top). Even at
// 240 bars that is only three DOM nodes, so a Pi 2 browser never reflows per
// bar and a refresh is a single innerHTML assignment.
function renderHistoryChart(payload) {
  if (!elHistorySvg) return;
  const bars = aggregateHistoryBuckets(
    payload && payload.buckets,
    (payload && payload.slot_seconds) || 60,
    HISTORY_BUCKET_SECONDS
  );
  const peak = bars.reduce((max, bar) => Math.max(max, bar.rx_bytes + bar.tx_bytes), 0);
  if (bars.length === 0 || peak <= 0) {
    elHistorySvg.innerHTML = '';
    // SVGElement has no `hidden` IDL property; toggle the attribute instead.
    elHistorySvg.setAttribute('hidden', '');
    if (elHistoryEmpty) {
      elHistoryEmpty.hidden = false;
      elHistoryEmpty.textContent = 'No traffic recorded in the last 24 h.';
    }
    if (elHistoryPeak) elHistoryPeak.textContent = '';
    return;
  }

  const nowSec = Math.floor(Date.now() / 1000);
  const slotWidth = HISTORY_VIEW_WIDTH / HISTORY_SLOTS;
  const barWidth = Math.max(1, slotWidth - 1);
  const plotHeight = HISTORY_BASELINE - HISTORY_TOP_PAD;
  let rxPath = '';
  let txPath = '';
  for (const bar of bars) {
    // Anchor each bar to its real age so a short history hugs the right edge
    // instead of stretching two bars across the whole 24 h window.
    const slot = Math.floor((nowSec - bar.timestamp) / HISTORY_BUCKET_SECONDS);
    if (slot < 0 || slot >= HISTORY_SLOTS) continue;
    const x = (HISTORY_SLOTS - 1 - slot) * slotWidth;
    const rxH = (bar.rx_bytes / peak) * plotHeight;
    const txH = (bar.tx_bytes / peak) * plotHeight;
    if (rxH > 0) {
      rxPath += `M${x.toFixed(1)} ${(HISTORY_BASELINE - rxH).toFixed(1)}h${barWidth.toFixed(1)}v${rxH.toFixed(1)}h${(-barWidth).toFixed(1)}Z`;
    }
    if (txH > 0) {
      txPath += `M${x.toFixed(1)} ${(HISTORY_BASELINE - rxH - txH).toFixed(1)}h${barWidth.toFixed(1)}v${txH.toFixed(1)}h${(-barWidth).toFixed(1)}Z`;
    }
  }

  elHistorySvg.innerHTML =
    `<line class="history-baseline" x1="0" y1="${HISTORY_BASELINE}" x2="${HISTORY_VIEW_WIDTH}" y2="${HISTORY_BASELINE}"></line>` +
    `<path class="history-rx" d="${rxPath}"></path>` +
    `<path class="history-tx" d="${txPath}"></path>`;
  elHistorySvg.removeAttribute('hidden');
  if (elHistoryEmpty) elHistoryEmpty.hidden = true;
  if (elHistoryPeak) elHistoryPeak.textContent = `Peak ${formatBytes(peak)} / 6 min`;
}

// startHistoryPoll fetches on load, then every HISTORY_POLL_MS while the tab
// is visible. The timer is managed so the 401 policy clears it exactly once.
function startHistoryPoll() {
  fetchHistory();
  if (state.historyTimer) return;
  state.historyTimer = managedInterval(() => {
    if (document.hidden) return;
    fetchHistory();
  }, HISTORY_POLL_MS);
}

// Shared placeholder renderer for the devices/sessions tables (plan D11).
function setTableState(tbody, colspan, message) {
  tbody.innerHTML = `<tr><td colspan="${colspan}" class="text-center py-4 text-muted">${escapeHTML(message)}</td></tr>`;
}

// D11: a signed-out dashboard must not keep showing data from the expired
// session behind the login modal.
function renderSignedOutTables() {
  if (elDevicesTbody) setTableState(elDevicesTbody, 7, 'Sign in to view registered targets.');
  if (elSessionsTbody) setTableState(elSessionsTbody, 8, 'Sign in to view active sessions.');
  if (elDevicesBadge) elDevicesBadge.textContent = '0';
  if (elSessionsBadge) elSessionsBadge.textContent = '0';
  if (elSessionsCount) elSessionsCount.textContent = '0';
  if (elActiveStreams) elActiveStreams.textContent = '0';
}

// Devices CRUD & Rendering
async function fetchDevices() {
  if (!state.devicesLoaded && !state.devicesError) renderDevicesTable();
  try {
    const res = await apiFetch('/api/v1/devices');
    if (res.ok) {
      const data = await res.json();
      state.devices = data.devices || [];
      if (data.statuses) {
        state.statuses = data.statuses;
      }
      state.bindErrors = data.bind_errors || {};
      state.devicesLoaded = true;
      state.devicesError = false;
      updateBindErrorBanner();
      renderDevicesTable();
    } else if (res.status !== 401) {
      state.devicesError = true;
      renderDevicesTable();
    }
  } catch (e) {
    state.devicesError = true;
    renderDevicesTable();
    console.warn('Failed to fetch devices:', e);
  }
}

// deviceRow builds one device's display HTML plus the plain values used by
// the client-side filter and sorter. The sortable fields are named exactly
// like the header data-sort keys so sortRows can stay generic (plan D14).
function deviceRow(dev) {
  // DeviceConfig carries lowercase JSON tags; no PascalCase fallbacks.
  const id = dev.id || '';
  const name = dev.name || id;
  const host = dev.host || '127.0.0.1';
  const port = dev.port ?? 5900;
  const vport = dev.virtual_port ?? 0;
  const mode2id = dev.mode2_id ?? 0;
  const vncType = dev.vnc_server_type || '';
  const enabled = dev.enabled ?? true;

  const st = state.statuses[id] || {};
  const bindErr = state.bindErrors[id] || '';
  let statusBadge = '<span class="status-badge offline">Offline</span>';
  let statusRank = 3;
  if (!enabled) {
    statusBadge = '<span class="status-badge pending">Disabled</span>';
    statusRank = 2;
  } else if (bindErr) {
    statusBadge = `<span class="status-badge conflict" title="${escapeHTML(bindErr)}">⚠️ Port Conflict</span>`;
    statusRank = 1;
  } else if (st.online) {
    statusBadge = '<span class="status-badge online">● Online</span>';
    statusRank = 0;
  }

  let modeStr = 'Direct';
  let portDetails = '';
  if (vport > 0) {
    modeStr = 'Mode 1';
    portDetails += `<code>:${vport}</code>`;
  }
  if (mode2id > 0) {
    if (portDetails) portDetails += ' / ';
    portDetails += `<code>ID:${mode2id}</code>`;
    modeStr = vport > 0 ? 'Mode 1 + 2' : 'Mode 2 (Reverse)';
  }
  if (!portDetails) portDetails = '<span class="text-muted">-</span>';
  if (enabled && bindErr) {
    portDetails += '<div class="port-conflict-note">⚠️ Port in use</div>';
  }

  const targetRTT = renderRTTBadge(st.target_rtt_ms);
  const html = `
      <tr>
        <td>${statusBadge}</td>
        <td>
          <strong>${escapeHTML(name)}</strong>
          <div class="text-muted cell-sub">${escapeHTML(id)}</div>
        </td>
        <td>
          <span class="badge secondary">${modeStr}</span>
          ${vncType ? `<div class="text-muted cell-sub">VNC: ${escapeHTML(vncType)}</div>` : ''}
        </td>
        <td><code>${escapeHTML(host)}:${port}</code></td>
        <td>${portDetails}</td>
        <td>${targetRTT}</td>
        <td class="text-right">
          <div class="btn-group">
            <button class="btn btn-sm btn-outline btn-test-dev" data-id="${escapeHTML(id)}">Test</button>
            <button class="btn btn-sm btn-outline btn-edit-dev" data-id="${escapeHTML(id)}">Edit</button>
            <button class="btn btn-sm btn-outline danger btn-del-dev" data-id="${escapeHTML(id)}">Delete</button>
          </div>
        </td>
      </tr>
    `;

  return {
    id,
    name,
    host: `${host}:${port}`,
    mode: modeStr,
    vncType,
    // Sortable fields, named after the header data-sort keys.
    status: statusRank,
    vport: vport * 1000000 + mode2id,
    rtt: typeof st.target_rtt_ms === 'number' ? st.target_rtt_ms : Number.POSITIVE_INFINITY,
    html,
  };
}

function renderDevicesTable() {
  if (elDevicesBadge) elDevicesBadge.textContent = state.devices.length;
  updateSortIndicators('devices-table', state.deviceSort);
  if (!elDevicesTbody) return;

  if (state.authEnabled && !state.authenticated) {
    setTableState(elDevicesTbody, 7, 'Sign in to view registered targets.');
    return;
  }
  if (!state.devicesLoaded) {
    setTableState(
      elDevicesTbody,
      7,
      state.devicesError ? 'Could not load registered targets. Retrying…' : 'Loading registered devices…'
    );
    return;
  }
  if (state.devices.length === 0) {
    setTableState(elDevicesTbody, 7, 'No VNC target devices configured. Click "+ Add Target" to register one.');
    return;
  }

  const rows = state.devices.map(deviceRow);
  const filtered = filterRows(rows, state.deviceFilter, ['id', 'name', 'host', 'mode', 'vncType']);
  const sorted = sortRows(filtered, state.deviceSort.key, state.deviceSort.dir);
  if (elDevicesBadge) {
    elDevicesBadge.textContent = filtered.length === rows.length ? String(rows.length) : `${filtered.length}/${rows.length}`;
  }
  if (sorted.length === 0) {
    setTableState(elDevicesTbody, 7, `No targets match "${state.deviceFilter}".`);
    return;
  }

  elDevicesTbody.innerHTML = sorted.map((row) => row.html).join('');
  attachDeviceRowEvents();
}

function attachDeviceRowEvents() {
  document.querySelectorAll('.btn-test-dev').forEach((btn) => {
    btn.onclick = async () => {
      const id = btn.getAttribute('data-id');
      if (!id) return;
      await withButtonBusy(btn, 'Testing…', async () => {
        try {
          const res = await apiFetch(`/api/v1/devices/${encodeURIComponent(id)}/test`, { method: 'POST' });
          if (!res.ok) {
            // A 401 already opened the login modal via the global policy.
            if (res.status !== 401) {
              showToast(`⚠️ Test failed for "${id}": ${await readApiError(res, res.statusText)}`, 'error');
            }
            return;
          }
          const st = await res.json();
          state.statuses[id] = st;
          renderDevicesTable();
          if (st.online) {
            const rtt = typeof st.target_rtt_ms === 'number' ? ` · ${st.target_rtt_ms.toFixed(1)} ms` : '';
            showToast(`✓ Target "${id}" is online${rtt}`, 'success');
          } else {
            showToast(`⚠️ Target "${id}" is offline${st.last_error ? `: ${st.last_error}` : ''}`, 'warning');
          }
        } catch (err) {
          showToast(`Network error testing "${id}": ${err.message}`, 'error');
        }
      });
    };
  });

  document.querySelectorAll('.btn-edit-dev').forEach((btn) => {
    btn.onclick = () => {
      const id = btn.getAttribute('data-id');
      const dev = state.devices.find((d) => d.id === id);
      if (dev) {
        openDeviceModal(dev);
      } else {
        // The list changed underneath us (deleted elsewhere): say so and refresh.
        showToast(`⚠️ Target "${id}" is no longer in the list; refreshing…`, 'warning');
        fetchDevices();
      }
    };
  });

  document.querySelectorAll('.btn-del-dev').forEach((btn) => {
    btn.onclick = async () => {
      const id = btn.getAttribute('data-id');
      if (!id) return;
      if (!confirm(`Are you sure you want to remove target machine "${id}"?`)) return;
      await withButtonBusy(btn, 'Deleting…', async () => {
        try {
          const res = await apiFetch(`/api/v1/devices/${encodeURIComponent(id)}`, { method: 'DELETE' });
          if (!res.ok) {
            if (res.status !== 401) {
              showToast(`⚠️ Could not remove "${id}": ${await readApiError(res, res.statusText)}`, 'error');
            }
            return;
          }
          showToast(`✓ Target "${id}" removed`, 'warning');
          await fetchDevices();
        } catch (err) {
          showToast(`Network error removing "${id}": ${err.message}`, 'error');
        }
      });
    };
  });
}

// Device Modal Dialog
if (elAddDevice) elAddDevice.onclick = () => openDeviceModal(null);

const btnModalClose = document.getElementById('modal-close-btn');
if (btnModalClose) btnModalClose.onclick = () => closeModal(elDeviceModal);

const btnModalCancel = document.getElementById('modal-cancel-btn');
if (btnModalCancel) btnModalCancel.onclick = () => closeModal(elDeviceModal);

function openDeviceModal(dev) {
  const isEdit = !!dev;
  document.getElementById('form-is-edit').value = isEdit ? 'true' : 'false';
  document.getElementById('device-modal-title').textContent = isEdit ? 'Edit VNC Target' : 'Add VNC Target';

  const id = dev ? dev.id || '' : '';
  const name = dev ? dev.name || '' : '';
  const host = dev ? dev.host || '' : '127.0.0.1';
  const port = dev ? dev.port ?? 5900 : 5900;
  const vport = dev ? dev.virtual_port ?? 0 : 0;
  const mode2id = dev ? dev.mode2_id ?? 0 : 0;
  const vncType = dev ? dev.vnc_server_type || '' : '';
  const enabled = dev ? dev.enabled ?? true : true;

  const idInput = document.getElementById('form-dev-id');
  idInput.value = id;
  idInput.readOnly = isEdit;

  document.getElementById('form-dev-name').value = name;
  document.getElementById('form-dev-host').value = host;
  document.getElementById('form-dev-port').value = port;
  document.getElementById('form-dev-vport').value = vport;
  document.getElementById('form-dev-mode2id').value = mode2id;
  document.getElementById('form-dev-vnc-type').value = vncType;
  document.getElementById('form-dev-enabled').checked = enabled;

  clearDeviceFormErrors();
  updateDeviceModeHint();
  openModal(elDeviceModal, {
    initialFocus: isEdit ? document.getElementById('form-dev-name') : idInput,
  });
}

// --- Device form validation (plan D6) --------------------------------------

// Mirrors the server's deviceIDPattern feedback so the same message appears
// before and after the request.
const DEVICE_ID_HELP = `Expected a lowercase slug matching ${DEVICE_ID_PATTERN.source} (max 64 chars).`;

function setFieldError(inputId, message) {
  const input = document.getElementById(inputId);
  const error = document.getElementById(`${inputId}-error`);
  if (input) {
    input.classList.toggle('invalid', !!message);
    input.setAttribute('aria-invalid', message ? 'true' : 'false');
  }
  if (error) {
    error.textContent = message || '';
    error.style.display = message ? 'block' : 'none';
  }
}

function clearDeviceFormErrors() {
  [
    'form-dev-id',
    'form-dev-name',
    'form-dev-host',
    'form-dev-port',
    'form-dev-vport',
    'form-dev-mode2id',
    'form-dev-vnc-type',
  ].forEach((id) => setFieldError(id, ''));
  const general = document.getElementById('device-form-error');
  if (general) {
    general.textContent = '';
    general.style.display = 'none';
  }
}

function showDeviceFormError(message) {
  const general = document.getElementById('device-form-error');
  if (general) {
    general.textContent = message;
    general.style.display = 'block';
  }
}

function readDeviceForm() {
  const value = (id) => document.getElementById(id)?.value ?? '';
  return {
    id: value('form-dev-id').trim(),
    name: value('form-dev-name').trim(),
    host: value('form-dev-host').trim(),
    port: parseInt(value('form-dev-port'), 10),
    virtual_port: parseInt(value('form-dev-vport'), 10) || 0,
    mode2_id: parseInt(value('form-dev-mode2id'), 10) || 0,
    vnc_server_type: value('form-dev-vnc-type').trim(),
    enabled: !!document.getElementById('form-dev-enabled')?.checked,
  };
}

// Mode 1 owns the target host/port (viewers connect to the virtual port and
// are forwarded there); Mode 2 reverse-only pairs by ID and never dials the
// target, so host/port stop being required in exactly that case - matching
// the server's isMode2ReverseOnly rule. isReverseOnlyMode2 lives in util.js.
function updateDeviceModeHint() {
  const hint = document.getElementById('form-mode-hint');
  if (!hint) return;
  const vport = parseInt(document.getElementById('form-dev-vport')?.value, 10) || 0;
  const mode2id = parseInt(document.getElementById('form-dev-mode2id')?.value, 10) || 0;
  const host = document.getElementById('form-dev-host')?.value.trim() || 'target';
  const port = parseInt(document.getElementById('form-dev-port')?.value, 10) || 5900;
  const reverseOnly = isReverseOnlyMode2(vport, mode2id);

  const hostInput = document.getElementById('form-dev-host');
  const portInput = document.getElementById('form-dev-port');
  if (hostInput) hostInput.required = !reverseOnly;
  if (portInput) portInput.required = !reverseOnly;
  const targetRow = document.getElementById('form-target-row');
  if (targetRow) targetRow.classList.toggle('mode-disabled', reverseOnly);

  hint.className = 'mode-hint';
  if (vport > 0 && mode2id > 0) {
    hint.textContent = `Mode 1 + 2: viewers connect to :${vport} → ${host}:${port}; reverse targets pair with ID ${mode2id}.`;
  } else if (vport > 0) {
    hint.textContent = `Mode 1: viewers connect to :${vport} and are forwarded to ${host}:${port}.`;
  } else if (mode2id > 0) {
    hint.className = 'mode-hint mode2';
    hint.textContent = `Mode 2 reverse-only: the target dials out and pairs with ID ${mode2id}; target host/port are not used.`;
  } else {
    hint.textContent = 'No listener yet: set a Mode 1 virtual port and/or a Mode 2 pairing ID to route traffic.';
  }
}

// Client-side mirror of config.Validate so the common mistakes appear inline
// instead of only as a server 400. The server stays authoritative.
function validateDeviceForm(payload, isEdit) {
  clearDeviceFormErrors();
  let ok = true;
  const fail = (field, message) => {
    setFieldError(field, message);
    ok = false;
  };

  if (!payload.id) {
    fail('form-dev-id', 'Device ID is required.');
  } else if (!isValidDeviceID(payload.id)) {
    fail('form-dev-id', DEVICE_ID_HELP);
  } else if (!isEdit && state.devices.some((d) => d.id === payload.id)) {
    fail('form-dev-id', `A target with ID "${payload.id}" already exists.`);
  }

  if (!payload.name) {
    fail('form-dev-name', 'Display name is required.');
  } else if ([...payload.name].length > 128) {
    fail('form-dev-name', 'Display name must be at most 128 characters.');
  }

  const reverseOnly = isReverseOnlyMode2(payload.virtual_port, payload.mode2_id);
  if (!reverseOnly) {
    if (!payload.host) fail('form-dev-host', 'Target host is required for Mode 1 / direct routing.');
    if (!Number.isInteger(payload.port) || payload.port < 1 || payload.port > 65535) {
      fail('form-dev-port', 'Target port must be 1-65535.');
    }
  }
  if (payload.host) {
    if (payload.host.length > 255) {
      fail('form-dev-host', 'Host must be at most 255 characters.');
    } else if (payload.host.includes('://')) {
      fail('form-dev-host', 'Use a bare hostname or IP, not a URL scheme.');
    } else if (/\s/.test(payload.host)) {
      fail('form-dev-host', 'Host must not contain whitespace.');
    }
  }

  if (!Number.isInteger(payload.virtual_port) || payload.virtual_port < 0 || payload.virtual_port > 65535) {
    fail('form-dev-vport', 'Virtual port must be 0-65535 (0 disables Mode 1).');
  }
  if (!Number.isInteger(payload.mode2_id) || payload.mode2_id < 0 || payload.mode2_id > 999999) {
    fail('form-dev-mode2id', 'Mode 2 ID must be 0-999999 (0 disables Mode 2).');
  }
  if (payload.vnc_server_type.length > 64) {
    fail('form-dev-vnc-type', 'VNC server type must be at most 64 characters.');
  }

  return ok;
}

// Route a server-side validation/conflict message to the field it concerns;
// anything unrecognized stays in the general alert.
function applyDeviceServerError(message) {
  const text = String(message || '');
  if (/already exists|invalid id|duplicate device id/i.test(text)) {
    setFieldError('form-dev-id', text);
  } else if (/port collision|virtual_port/i.test(text)) {
    setFieldError('form-dev-vport', text);
  } else if (/mode2_id/i.test(text)) {
    setFieldError('form-dev-mode2id', text);
  } else if (/host/i.test(text)) {
    setFieldError('form-dev-host', text);
  } else if (/name/i.test(text)) {
    setFieldError('form-dev-name', text);
  } else if (/target port/i.test(text)) {
    setFieldError('form-dev-port', text);
  } else {
    showDeviceFormError(text);
  }
}

// Clear a field's inline error as soon as the user edits it.
[
  'form-dev-id',
  'form-dev-name',
  'form-dev-host',
  'form-dev-port',
  'form-dev-vport',
  'form-dev-mode2id',
  'form-dev-vnc-type',
].forEach((id) => {
  const input = document.getElementById(id);
  if (!input) return;
  input.addEventListener('input', () => {
    setFieldError(id, '');
    if (id === 'form-dev-vport' || id === 'form-dev-mode2id' || id === 'form-dev-host' || id === 'form-dev-port') {
      updateDeviceModeHint();
    }
  });
});

let deviceSubmitBusy = false;

if (elDeviceForm) {
  elDeviceForm.addEventListener('submit', async (e) => {
    e.preventDefault();
    if (deviceSubmitBusy) return;

    const isEdit = document.getElementById('form-is-edit').value === 'true';
    const payload = readDeviceForm();
    if (!validateDeviceForm(payload, isEdit)) {
      const firstInvalid = elDeviceForm.querySelector('.form-control.invalid');
      if (firstInvalid) firstInvalid.focus();
      return;
    }

    const url = isEdit ? `/api/v1/devices/${encodeURIComponent(payload.id)}` : '/api/v1/devices';
    const method = isEdit ? 'PUT' : 'POST';
    const submit = document.getElementById('modal-submit-btn');

    deviceSubmitBusy = true;
    if (submit) {
      submit.disabled = true;
      submit.classList.add('btn-loading');
      submit.setAttribute('aria-busy', 'true');
      submit.textContent = 'Saving…';
    }
    try {
      const res = await apiJSON(url, { method, body: payload });
      if (!res.ok) {
        if (res.status !== 401) {
          const message = await readApiError(res, res.statusText);
          applyDeviceServerError(message);
          showToast(`⚠️ ${message}`, 'error');
        }
        return;
      }
      const resData = await res.json().catch(() => ({}));
      closeModal(elDeviceModal);
      await fetchDevices();
      const targetName = payload.name || payload.id;
      if (resData.bind_error) {
        showToast(`⚠️ Target "${targetName}" saved, but ${resData.bind_error}`, 'warning');
      } else {
        let detail = '';
        if (payload.virtual_port > 0) {
          detail = `listening on port :${payload.virtual_port}`;
        } else if (payload.mode2_id > 0) {
          detail = `ready for Mode 2 reverse ID:${payload.mode2_id}`;
        } else {
          detail = 'configured';
        }
        showToast(isEdit ? `✓ Target "${targetName}" updated!` : `✓ Target "${targetName}" is live! (${detail})`, 'success');
      }
    } catch (err) {
      showDeviceFormError(`Network error: ${err.message}`);
      showToast(`Network error saving device: ${err.message}`, 'error');
    } finally {
      deviceSubmitBusy = false;
      if (submit) {
        submit.disabled = false;
        submit.classList.remove('btn-loading');
        submit.removeAttribute('aria-busy');
        submit.textContent = 'Save Device';
      }
    }
  });
}

// Sessions Table Rendering
// sessionRow mirrors deviceRow: display HTML plus the plain values used by the
// filter input and the sortable headers (plan D14).
function sessionRow(s) {
  const clientRTT = renderRTTBadge(s.client_rtt_ms);
  const targetRTT = renderRTTBadge(s.target_rtt_ms);
  const rx = s.rx_bytes_sec || 0;
  const tx = s.tx_bytes_sec || 0;
  const html = `
      <tr>
        <td><code>${escapeHTML(s.session_id)}</code></td>
        <td>
          <strong>${escapeHTML(s.device_name || s.device_id)}</strong>
          <div class="text-muted cell-sub">${escapeHTML(s.device_id)}</div>
        </td>
        <td><span class="badge secondary">${escapeHTML(s.mode)}</span></td>
        <td>
          <div>${escapeHTML(s.client_ip)}</div>
          <small class="text-muted">RTT: ${clientRTT}</small>
        </td>
        <td>
          <div>${escapeHTML(s.target_ip)}</div>
          <small class="text-muted">RTT: ${targetRTT}</small>
        </td>
        <td>
          <div>↓ ${formatBytes(rx)}/s | ↑ ${formatBytes(tx)}/s</div>
          <small class="text-muted">${formatBytes(s.rx_bytes_total + s.tx_bytes_total)} total</small>
        </td>
        <td>${formatDuration(s.duration_seconds)}</td>
        <td class="text-right">
          <button class="btn btn-sm btn-outline danger btn-disconnect-sess" data-id="${escapeHTML(s.session_id)}">Disconnect</button>
        </td>
      </tr>
    `;
  return {
    session: s.session_id || '',
    device: s.device_name || s.device_id || '',
    mode: s.mode || '',
    client: s.client_ip || '',
    target: s.target_ip || '',
    speed: rx + tx,
    duration: s.duration_seconds || 0,
    html,
  };
}

function renderSessionsTable(sessions) {
  const list = Array.isArray(sessions) ? sessions : [];
  // Keep the latest frame so sort/filter clicks can re-render without waiting
  // for the next 1 Hz telemetry update.
  state.lastSessions = list;
  updateSortIndicators('sessions-table', state.sessionSort);
  if (elSessionsBadge) elSessionsBadge.textContent = list.length;
  if (elSessionsCount) elSessionsCount.textContent = list.length;
  if (elActiveStreams) elActiveStreams.textContent = list.length;
  if (!elSessionsTbody) return;

  if (state.authEnabled && !state.authenticated) {
    setTableState(elSessionsTbody, 8, 'Sign in to view active sessions.');
    return;
  }
  if (!state.sessionsSeen) {
    setTableState(elSessionsTbody, 8, 'Waiting for telemetry…');
    return;
  }
  if (list.length === 0) {
    setTableState(elSessionsTbody, 8, 'No active VNC client streams connected.');
    return;
  }

  const rows = list.map(sessionRow);
  const filtered = filterRows(rows, state.sessionFilter, ['session', 'device', 'mode', 'client', 'target']);
  const sorted = sortRows(filtered, state.sessionSort.key, state.sessionSort.dir);
  if (elSessionsBadge) {
    elSessionsBadge.textContent = filtered.length === rows.length ? String(rows.length) : `${filtered.length}/${rows.length}`;
  }
  if (sorted.length === 0) {
    setTableState(elSessionsTbody, 8, `No sessions match "${state.sessionFilter}".`);
    return;
  }

  elSessionsTbody.innerHTML = sorted.map((row) => row.html).join('');
  document.querySelectorAll('.btn-disconnect-sess').forEach((btn) => {
    btn.onclick = async () => {
      const id = btn.getAttribute('data-id');
      if (!id) return;
      await withButtonBusy(btn, 'Disconnecting…', async () => {
        try {
          const res = await apiFetch(`/api/v1/sessions/${encodeURIComponent(id)}`, { method: 'DELETE' });
          if (!res.ok) {
            if (res.status !== 401) {
              showToast(`⚠️ Could not disconnect ${shortID(id)}: ${await readApiError(res, res.statusText)}`, 'error');
            }
            return;
          }
          showToast(`✓ Session ${shortID(id)} disconnected`, 'success');
        } catch (err) {
          showToast(`Network error disconnecting ${shortID(id)}: ${err.message}`, 'error');
        }
      });
    };
  });
}

// Logs Viewer
async function fetchLogs() {
  try {
    const res = await apiFetch('/api/v1/logs');
    if (res.ok) {
      const lines = await res.json();
      if (lines && lines.length > 0 && elLogContent) {
        elLogContent.textContent = lines.map((l) => l.formatted).join('\n');
        // Follow the tail only while the user is pinned to the bottom;
        // scrolling up must not be yanked back down (plan D13).
        if (elLogViewer && state.logPinned) elLogViewer.scrollTop = elLogViewer.scrollHeight;
      } else if (elLogContent) {
        elLogContent.textContent = 'No event logs recorded yet.';
      }
    }
  } catch (e) {
    console.warn('Failed to fetch logs:', e);
  }
}

// --- Log auto-refresh with pause-on-scroll (plan D13) ----------------------

function isLogAtBottom() {
  if (!elLogViewer) return true;
  return elLogViewer.scrollHeight - elLogViewer.scrollTop - elLogViewer.clientHeight <= LOG_BOTTOM_THRESHOLD_PX;
}

function setLogRefreshIndicator(paused) {
  if (!elLogRefreshState) return;
  elLogRefreshState.hidden = !(state.logAutoRefresh && paused);
  if (!elLogRefreshState.hidden) elLogRefreshState.textContent = '⏸ paused (scrolled)';
}

function stopLogAutoRefresh() {
  clearManagedTimer(state.logRefreshTimer);
  state.logRefreshTimer = null;
}

function resetLogAutoRefresh() {
  state.logAutoRefresh = false;
  stopLogAutoRefresh();
  if (elLogAutoRefresh) elLogAutoRefresh.checked = false;
  setLogRefreshIndicator(false);
}

function startLogAutoRefresh() {
  state.logAutoRefresh = true;
  fetchLogs();
  stopLogAutoRefresh();
  state.logRefreshTimer = managedInterval(() => {
    if (document.hidden || !state.logPinned) return;
    fetchLogs();
  }, LOG_REFRESH_MS);
  setLogRefreshIndicator(!state.logPinned);
}

if (elLogAutoRefresh) {
  elLogAutoRefresh.addEventListener('change', () => {
    if (elLogAutoRefresh.checked) startLogAutoRefresh();
    else resetLogAutoRefresh();
  });
}

// Pause when the user scrolls away from the bottom, resume when they return.
if (elLogViewer) {
  elLogViewer.addEventListener('scroll', () => {
    const atBottom = isLogAtBottom();
    if (atBottom === state.logPinned) return;
    state.logPinned = atBottom;
    setLogRefreshIndicator(!atBottom);
    if (atBottom && state.logAutoRefresh) fetchLogs();
  }, { passive: true });
}

const btnRefreshLogs = document.getElementById('btn-refresh-logs');
if (btnRefreshLogs) btnRefreshLogs.onclick = fetchLogs;

// Clear Logs and Reset Meters are different destructive actions behind the
// same endpoint: each sends its own ?scope= and its confirmation names exactly
// what is lost and what is kept (plan D5, §14.11).
if (elClearLogs) {
  elClearLogs.onclick = async () => {
    const ok = confirm(
      'Clear Logs?\n\n' +
        'This empties the in-memory event log ring only.\n' +
        'Traffic meters and the 24 h bandwidth history are kept.'
    );
    if (!ok) return;
    await withButtonBusy(elClearLogs, 'Clearing…', async () => {
      try {
        const res = await apiFetch('/api/v1/system/reset-counters?scope=logs', { method: 'POST' });
        if (!res.ok) {
          if (res.status !== 401) {
            showToast(`⚠️ Could not clear logs: ${await readApiError(res, res.statusText)}`, 'error');
          }
          return;
        }
        if (elLogContent) elLogContent.textContent = 'Logs cleared.';
        showToast('✓ In-memory event log cleared', 'success');
      } catch (err) {
        showToast(`Network error clearing logs: ${err.message}`, 'error');
      }
    });
  };
}

if (elResetCounters) {
  elResetCounters.onclick = async () => {
    const ok = confirm(
      'Reset Meters?\n\n' +
        'This zeroes the cumulative RX/TX byte counters and the 24 h bandwidth history.\n' +
        'Active sessions and the in-memory event log are kept.'
    );
    if (!ok) return;
    await withButtonBusy(elResetCounters, 'Resetting…', async () => {
      try {
        const res = await apiFetch('/api/v1/system/reset-counters?scope=traffic', { method: 'POST' });
        if (!res.ok) {
          if (res.status !== 401) {
            showToast(`⚠️ Could not reset meters: ${await readApiError(res, res.statusText)}`, 'error');
          }
          return;
        }
        showToast('✓ Traffic meters and 24 h history reset', 'success');
        fetchHistory();
      } catch (err) {
        showToast(`Network error resetting meters: ${err.message}`, 'error');
      }
    });
  };
}

// --- Table sort/filter wiring (plan D14) -----------------------------------

function updateSortIndicators(tableId, sortState) {
  const table = document.getElementById(tableId);
  if (!table) return;
  table.querySelectorAll('th[data-sort]').forEach((th) => {
    const active = !!sortState.key && th.dataset.sort === sortState.key;
    th.setAttribute('aria-sort', active ? (sortState.dir === 'desc' ? 'descending' : 'ascending') : 'none');
  });
}

// wireSortableTable binds click (and Enter/Space for keyboard users) on every
// header that declares data-sort, toggling asc/desc for the active column.
function wireSortableTable(tableId, sortState, rerender) {
  const table = document.getElementById(tableId);
  if (!table) return;
  table.querySelectorAll('th[data-sort]').forEach((th) => {
    const activate = () => {
      const next = nextSortState(sortState, th.dataset.sort);
      sortState.key = next.key;
      sortState.dir = next.dir;
      rerender();
    };
    th.addEventListener('click', activate);
    th.addEventListener('keydown', (event) => {
      if (event.key === 'Enter' || event.key === ' ') {
        event.preventDefault();
        activate();
      }
    });
  });
}

wireSortableTable('devices-table', state.deviceSort, renderDevicesTable);
wireSortableTable('sessions-table', state.sessionSort, () => renderSessionsTable(state.lastSessions));

if (elDevicesFilter) {
  elDevicesFilter.addEventListener('input', () => {
    state.deviceFilter = elDevicesFilter.value;
    renderDevicesTable();
  });
}

if (elSessionsFilter) {
  elSessionsFilter.addEventListener('input', () => {
    state.sessionFilter = elSessionsFilter.value;
    renderSessionsTable(state.lastSessions);
  });
}

// 5 s fallback refresh while the telemetry socket is down; skipped in hidden
// tabs (the visibility handler refreshes on return). Metrics are fetched here
// too so version/arch and the subsystem gauges keep updating without the WS.
function startStatusPoll() {
  if (state.statusPollTimer) return;
  state.statusPollTimer = managedInterval(() => {
    if (document.hidden) return;
    if (!state.ws || state.ws.readyState !== WebSocket.OPEN) {
      fetchDevices();
      fetchMetricsSnapshot();
    }
  }, STATUS_POLL_MS);
}

// Idempotent dashboard startup (plan D3): the initial bootstrap, login
// success and setup success all funnel here. Every timer is guarded by its
// state slot and initWebSocket reuses a connecting/open socket, so re-running
// this never creates duplicate sockets or timers.
function startDashboard() {
  state.wsPaused = false;
  startBadgeTicker();
  startStatusPoll();
  startHistoryPoll();
  initWebSocket();
  fetchMetricsSnapshot();
  fetchDevices();
  fetchLogs();
}

// Initialize
(async () => {
  startBadgeTicker();
  updateWsBadge();
  const authed = await checkAuth();
  if (authed) {
    startDashboard();
  } else {
    state.wsPaused = true;
    updateWsBadge();
  }
})();
