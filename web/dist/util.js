// Pure formatting and validation helpers for the μVNC Relay dashboard.
// Served directly as an ES module: no bundler, no build step (DEC1/DEC15).

// isLoopbackHost reports whether the dashboard is reached over loopback.
export function isLoopbackHost(host) {
  return host === 'localhost' || host === '127.0.0.1' || host === '::1' || host === '[::1]';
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

export function renderRTTBadge(ms) {
  if (ms === undefined || ms === null || ms <= 0) return '<span class="text-muted">-</span>';
  let cls = 'fast';
  if (ms > 50) cls = 'med';
  if (ms > 150) cls = 'slow';
  return `<span class="rtt-val ${cls}">${ms.toFixed(1)} ms</span>`;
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
