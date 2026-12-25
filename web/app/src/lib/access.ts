// Access tokens for a hive (ADR-0004): issued by the cloud for the signed-in
// account, sent to the hive as Bearer. Online tokens live 15 minutes; the
// query refreshes a minute before expiry while a page uses the hive.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { CamhiveError, unwrap, type AccessGrant } from "@camhive/api";
import { api } from "./api";
import { clientID } from "./clientId";
import { retryAfterSeconds } from "./retryAfter";

export const REFRESH_MARGIN_MS = 60_000;
export const MIN_REFRESH_MS = 5_000;
/** Timers cannot exceed a signed 32-bit millisecond count; offline tokens (7 days) stay below this anyway. */
export const MAX_REFRESH_MS = 24 * 3_600_000;

/**
 * Milliseconds until the token should be renewed: REFRESH_MARGIN_MS before
 * expiry, or halfway through a token with less than twice that left (one
 * the cloud cut at a grant's end, #85), never sooner than MIN_REFRESH_MS.
 */
export function msUntilRefresh(expiresAt: string, now = Date.now()): number {
  const left = Date.parse(expiresAt) - now;
  return Math.min(MAX_REFRESH_MS, Math.max(MIN_REFRESH_MS, left - Math.min(REFRESH_MARGIN_MS, left / 2)));
}

const request = (hiveID: string, client: string, offline: boolean, renewal: boolean) =>
  api.POST("/v1/hives/{id}/access", { params: { path: { id: hiveID } }, body: { client, client_id: clientID(), offline, renewal } });

/**
 * What the cloud refused for now (429, #189) and until when: online and
 * offline tokens of a hive apart, as the cloud limits them. Until then whoever asks gets the same refusal here and nobody asks
 * the cloud. An entry stays until the next answer, so that a view that lives
 * on the offline grant meanwhile does not blink while the app asks again. A
 * reload starts empty: the person may always try.
 */
const refused = new Map<string, { until: number; answer: Awaited<ReturnType<typeof request>> }>();
const refusedKey = (hiveID: string, offline: boolean) => `${hiveID} ${offline}`;

let account: string | null = null;

/**
 * The refusals are the signed-in account's: session.ts says who that is each
 * time the cloud does, null after a sign-out, and another account starts
 * empty. A refusal that came before the first answer stays.
 */
export function refusalsBelongTo(id: string | null): void {
  if (account !== null && id !== account) refused.clear();
  account = id;
}

/** The wait in Retry-After in milliseconds: a minute when it does not say, never so short that the app loops or so long that only a reload helps. */
const waitMs = (headers: Headers) => Math.min(600, Math.max(5, retryAfterSeconds(headers) ?? 60)) * 1000;

/** The cloud's last answer to a request for an online token of this hive was a refusal. */
export function accessRefused(hiveID: string): boolean {
  return refused.has(refusedKey(hiveID, false));
}

/** `renewal`: a page that had access asks again by itself, so no other device may lose its session for it. */
export async function issueAccess(hiveID: string, opts: { offline?: boolean; client?: string; renewal?: boolean } = {}): Promise<AccessGrant> {
  const offline = opts.offline ?? false;
  const key = refusedKey(hiveID, offline);
  const held = refused.get(key);
  if (held && Date.now() < held.until) return unwrap(held.answer);
  const client = opts.client ?? (typeof navigator !== "undefined" ? navigator.userAgent.slice(0, 120) : "web");
  const answer = await request(hiveID, client, offline, opts.renewal ?? false);
  if (answer.response.status === 429) refused.set(key, { until: Date.now() + waitMs(answer.response.headers), answer });
  else refused.delete(key);
  return unwrap(answer);
}

export const isRefusal = (err: unknown) => err instanceof CamhiveError && err.status === 429;

/** When a page asks again by itself: once a refusal is over, or before its token ends; never without either. */
function nextRequest(hiveID: string, state: { data?: AccessGrant; error: unknown }): number | false {
  if (isRefusal(state.error)) return Math.max(1000, (refused.get(refusedKey(hiveID, false))?.until ?? 0) - Date.now());
  return state.data ? msUntilRefresh(state.data.expires_at) : false;
}

/** Current grant for the hive, renewed before it expires; `enabled: false` while no page needs it. Falls back to a stored offline grant when the cloud is unreachable (see offline.ts). */
export function useAccess(hiveID: string | undefined, opts: { enabled?: boolean } = {}) {
  const qc = useQueryClient();
  return useQuery({
    queryKey: ["access", hiveID],
    queryFn: () => issueAccess(hiveID!, { renewal: qc.getQueryData(["access", hiveID]) !== undefined }),
    enabled: !!hiveID && (opts.enabled ?? true),
    staleTime: Infinity,
    refetchInterval: (q) => nextRequest(hiveID!, q.state),
    refetchOnWindowFocus: false,
    retry: (failures, err) => failures < 1 && !isRefusal(err),
  });
}
