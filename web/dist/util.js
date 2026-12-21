// Pure formatting and validation helpers for the μVNC Relay dashboard.
// Served directly as an ES module: no bundler, no build step (DEC1/DEC15).

// isLoopbackHost reports whether the dashboard is reached over loopback.
export function isLoopbackHost(host) {
  return host === 'localhost' || host === '127.0.0.1' || host === '::1' || host === '[::1]';
}

// Device IDs are URL-safe slugs: the server pattern is
// ^[a-z0-9][a-z0-9._-]{0,63}$ (internal/config config.deviceIDPattern), so the
// form can reject a bad ID before the request is sent.
export const DEVICE_ID_PATTERN = /^[a-z0-9][a-z0-9._-]{0,63}$/;

export function isValidDeviceID(id) {
  return DEVICE_ID_PATTERN.test(id);
}

// The server enforces a 10-72 byte password policy (bcrypt's 72-byte limit),
// so count UTF-8 bytes rather than UTF-16 code units.
export function passwordByteLength(value) {
  return new TextEncoder().encode(value).length;
}

export function formatBytes(bytes) {
  if (!bytes || bytes === 0) return '0 B';
  const k = 1024;
  const sizes = ['B', 'KB', 'MB', 'GB', 'TB'];
  const i = Math.floor(Math.log(bytes) / Math.log(k));
  return parseFloat((bytes / Math.pow(k, i)).toFixed(1)) + ' ' + sizes[i];
}

export function formatDuration(sec) {
  if (!sec || sec < 0) return '0s';
  const h = Math.floor(sec / 3600);
  const m = Math.floor((sec % 3600) / 60);
  const s = sec % 60;
  if (h > 0) return `${h}h ${m}m ${s}s`;
  if (m > 0) return `${m}m ${s}s`;
  return `${s}s`;
}

// shortID keeps session IDs readable in toasts.
export function shortID(id) {
  const text = String(id || '');
  return text.length > 18 ? `${text.slice(0, 18)}…` : text;
}

// isReverseOnlyMode2 mirrors the server's isMode2ReverseOnly rule: a device
// with a Mode 2 ID but no Mode 1 virtual port never dials the target, so its
// host/port fields are optional.
export function isReverseOnlyMode2(vport, mode2id) {
  return Number(mode2id) > 0 && Number(vport) === 0;
}

export function renderRTTBadge(ms) {
  if (ms === undefined || ms === null || ms <= 0) return '<span class="text-muted">-</span>';
  let cls = 'fast';
  let label = 'fast';
  if (ms > 50) {
    cls = 'med';
    label = 'medium';
  }
  if (ms > 150) {
    cls = 'slow';
    label = 'slow';
  }
  // The speed word is for screen readers: color must never be the only signal.
  return `<span class="rtt-val ${cls}">${ms.toFixed(1)} ms<span class="sr-only"> (${label})</span></span>`;
}

export function escapeHTML(str) {
  if (!str) return '';
  return String(str)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}

// --- Listener bind errors (plan D10) ----------------------------------------

// bindErrorSignature turns the bind_errors map (device ID -> listener error)
// into a stable string used to de-duplicate banner re-raises: the same error
// set keeps the banner dismissed, while a new or changed error raises it again.
export function bindErrorSignature(errors) {
  if (!errors || typeof errors !== 'object') return '';
  return Object.keys(errors)
    .filter((id) => errors[id])
    .sort()
    .map((id) => `${id}\u0000${errors[id]}`)
    .join('\u0001');
}

// --- 24 h bandwidth history (plan D2) --------------------------------------

// The history endpoint serves one bucket per minute (1,440 slots = 24 h). The
// chart folds six minutes into one bar so 24 h is at most 240 bars.
export const HISTORY_SLOT_SECONDS = 60;
export const HISTORY_BUCKET_SECONDS = 360;
export const HISTORY_MAX_BARS = 240;

// aggregateHistoryBuckets folds the endpoint's 1-minute buckets into 6-minute
// bars: buckets are epoch-aligned, RX/TX bytes are summed, output stays oldest
// first and only the newest HISTORY_MAX_BARS groups are kept. The input is
// bounded by the server ring (1,440), so this stays O(n) and allocation-light.
export function aggregateHistoryBuckets(
  buckets,
  slotSeconds = HISTORY_SLOT_SECONDS,
  targetSeconds = HISTORY_BUCKET_SECONDS
) {
  if (!Array.isArray(buckets) || buckets.length === 0) return [];
  const slot = Number(slotSeconds) > 0 ? Number(slotSeconds) : HISTORY_SLOT_SECONDS;
  const target = Number(targetSeconds) >= slot ? Number(targetSeconds) : slot;
  const groups = new Map();
  for (const bucket of buckets) {
    if (!bucket) continue;
    const ts = Number(bucket.timestamp) || 0;
    const start = Math.floor(ts / target) * target;
    let group = groups.get(start);
    if (!group) {
      group = { timestamp: start, rx_bytes: 0, tx_bytes: 0 };
      groups.set(start, group);
    }
    group.rx_bytes += Number(bucket.rx_bytes) || 0;
    group.tx_bytes += Number(bucket.tx_bytes) || 0;
  }
  return [...groups.values()].sort((a, b) => a.timestamp - b.timestamp).slice(-HISTORY_MAX_BARS);
}

// --- Table filter/sort (plan D14) ------------------------------------------

// filterRows keeps rows whose text fields contain the query (case-insensitive).
// A blank query returns a shallow copy so callers always get a fresh array.
export function filterRows(rows, query, fields) {
  const list = Array.isArray(rows) ? rows : [];
  const q = String(query || '').trim().toLowerCase();
  if (!q) return list.slice();
  return list.filter((row) =>
    fields.some((field) => String(row[field] ?? '').toLowerCase().includes(q))
  );
}

// sortRows returns a stable copy sorted by one field: numbers compare
// numerically, everything else with a numeric-aware locale compare. Missing
// fields (undefined/null) always sort last, in both directions. dir is 'asc'
// or 'desc'.
export function sortRows(rows, key, dir = 'asc') {
  const list = Array.isArray(rows) ? rows : [];
  if (!key) return list.slice();
  const sign = dir === 'desc' ? -1 : 1;
  return list
    .map((row, index) => ({ row, index }))
    .sort((a, b) => {
      const va = a.row[key];
      const vb = b.row[key];
      const aMissing = va === undefined || va === null;
      const bMissing = vb === undefined || vb === null;
      if (aMissing || bMissing) {
        if (aMissing && bMissing) return a.index - b.index;
        return aMissing ? 1 : -1;
      }
      let cmp;
      if (typeof va === 'number' && typeof vb === 'number') {
        cmp = va - vb;
        if (Number.isNaN(cmp)) cmp = 0;
      } else {
        cmp = String(va).localeCompare(String(vb), undefined, {
          numeric: true,
          sensitivity: 'base',
        });
      }
      return cmp * sign || a.index - b.index;
    })
    .map((entry) => entry.row);
}

// nextSortState toggles a column: same key flips asc/desc, a new key starts asc.
export function nextSortState(current, key) {
  const same = current && current.key === key;
  return { key, dir: same && current.dir === 'asc' ? 'desc' : 'asc' };
}

// --- Toast stack (plan D12) -------------------------------------------------

// At most three toasts are visible; older ones are dropped early.
export const MAX_VISIBLE_TOASTS = 3;

// toastKey identifies a toast for de-duplication: the same message and type
// collapse into one entry with a counter instead of stacking DOM nodes.
export function toastKey(message, type) {
  return `${type || 'success'}\u0000${String(message)}`;
}

// planToastStack decides how an incoming toast changes the visible stack.
// Entries are plain objects ({ key, count, ...extra }) oldest first; extra
// fields (DOM node, timer id) are preserved by the shallow copies so the
// caller can reconcile the plan against the DOM. Returns the next stack, the
// entry to render, whether it was a duplicate, and the entry to evict (if the
// cap was exceeded).
export function planToastStack(entries, incoming, max = MAX_VISIBLE_TOASTS) {
  const list = Array.isArray(entries) ? entries : [];
  const key = incoming && incoming.key;
  const cap = Number(max) > 0 ? Number(max) : MAX_VISIBLE_TOASTS;
  const next = list.map((entry) => ({ ...entry }));
  const existing = next.findIndex((entry) => entry.key === key);
  if (existing !== -1) {
    next[existing].count = (next[existing].count || 1) + 1;
    return { entries: next, target: next[existing], duplicate: true, evicted: null };
  }
  next.push({ ...incoming, count: 1 });
  let evicted = null;
  while (next.length > cap) evicted = next.shift();
  return { entries: next, target: next[next.length - 1], duplicate: false, evicted };
}

