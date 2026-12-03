// SSE reconnect timing. The event stream drops on every redeploy and on every
// restart of the server, so the first retry has to be quick; it is the LATER
// ones that must not keep hammering a server that is still down.
//
// The delay used to be a flat 1500 ms with no growth, so every open tab asked
// a dead server 40 times a minute for as long as it stayed dead — and
// `docker compose up -d --build` keeps it dead for longer than that.
export const RECONNECT_MIN_MS = 1500;
export const RECONNECT_MAX_MS = 30000;
export const RECONNECT_JITTER_MS = 500;

/**
 * nextReconnectDelay doubles the previous delay up to RECONNECT_MAX_MS and adds
 * a little jitter, so several open tabs do not all come back in the same
 * instant. rand is injectable for the tests.
 */
export function nextReconnectDelay(prev: number, rand: () => number = Math.random): number {
  const base = Math.min(Math.max(prev, RECONNECT_MIN_MS) * 2, RECONNECT_MAX_MS);
  return base + Math.floor(rand() * RECONNECT_JITTER_MS);
}
