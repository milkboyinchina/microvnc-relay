// Fetch wrappers for the μVNC Relay REST API. Every request funnels through
// apiFetch so a single 401 policy applies to the whole dashboard (DEC1).

let unauthorizedHandler = () => {};

// setUnauthorizedHandler installs the policy that runs when an authenticated
// request returns 401 (expired or revoked session). The default is a no-op.
export function setUnauthorizedHandler(fn) {
  unauthorizedHandler = typeof fn === 'function' ? fn : () => {};
}

// A 401 from these endpoints means bad credentials, not an expired session,
// so they never trigger the session-expiry policy.
const PUBLIC_AUTH_PATHS = ['/api/v1/login', '/api/v1/auth/setup'];

// apiFetch is the only place that calls fetch: it forwards the request and
// reports session-expiry 401s to the registered handler.
export async function apiFetch(path, options = {}) {
  const res = await fetch(path, options);
  if (res.status === 401 && !PUBLIC_AUTH_PATHS.some((p) => path.startsWith(p))) {
    unauthorizedHandler(res);
  }
  return res;
}

// apiJSON sends JSON when a body is given (and always sets the content type
// for it); otherwise it is a plain method call.
export function apiJSON(path, { method = 'GET', body } = {}) {
  const options = { method };
  if (body !== undefined) {
    options.headers = { 'Content-Type': 'application/json' };
    options.body = JSON.stringify(body);
  }
  return apiFetch(path, options);
}
