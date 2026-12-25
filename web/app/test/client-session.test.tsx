// A session belongs to a client, and only a person takes another client's
// slot (#179, ADR-0004): who the app says it is, what its timer asks for, and
// what a page does when its session was ended.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, renderHook, screen, waitFor } from "@testing-library/react";
import { createMemoryHistory } from "@tanstack/react-router";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { ReactNode } from "react";
import { App } from "../src/App";
import { makeRouter } from "../src/router";
import { transport } from "../src/lib/transport";
import { reportCloud, resetCloudForTest } from "../src/lib/cloud";
import { issueAccess, refusalsBelongTo } from "../src/lib/access";
import { clientID } from "../src/lib/clientId";
import { EVICTION_POLL_MS } from "../src/lib/eviction";
import { writeLocal } from "../src/lib/localLogin";
import { readOffline, writeOffline } from "../src/lib/offline";
import { useMe, useSignOut } from "../src/lib/session";
import { useGrant } from "../src/lib/useGrant";
import i18n from "../src/i18n";
import en from "../src/i18n/en.json";

type Ask = { client?: string; client_id?: string; offline: boolean; renewal: boolean };

const json = (status: number, body: unknown, headers: Record<string, string> = {}) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json", ...headers } });
const hiveOf = (id: string) => ({ id, name: "Home", status: "active", online: true, claimed_at: "2026-11-09T00:00:00Z", capabilities: [], lan: { host: `${id}.h.camhive.app`, port: 16017, addrs: ["192.168.1.20"], cert_issuer: "letsencrypt" }, relay_host: `${id}.relay.camhive.app` });
const grantOf = (id: string, session: string, offline = false) => ({ token: `tok ${session}`, session_id: session, expires_at: new Date(Date.now() + (offline ? 7 * 86_400_000 : 900_000)).toISOString(), offline, role: "owner", cameras: ["*"], hive: hiveOf(id), quality: "full", ice_servers: [] });
const slotTaken = (after = "600") => json(429, { error: { code: "session_limit", message: "" } }, { "Retry-After": after });

/** The cloud for hive `id`: `sessions` are the live ones, `issue` answers each request for an online token. `home`: the hive answers on the LAN; `offline: false`: no offline token to be had. */
function cloudOf(id: string, opts: { home?: boolean; offline?: boolean; sessions: string[]; issue: (n: number, ask: Ask) => Response; me?: () => Response }) {
  const asked: Ask[] = [];
  vi.stubGlobal("fetch", (async (input: RequestInfo | URL, init?: RequestInit) => {
    const req = new Request(input, init);
    const u = new URL(req.url);
    if ((u.host.startsWith(`${id}.h.`) || u.host.startsWith("192.168.1.20")) && !opts.home) throw new TypeError("Failed to fetch");
    switch (`${req.method} ${u.pathname}`) {
      case "POST /v1/auth/logout": return new Response(null, { status: 204 });
      case "GET /v1/me": return opts.me?.() ?? json(200, { id: "acc_1", email: "anna@example.de", locale: "en", totp_enabled: false, created_at: "2026-11-09T00:00:00Z" });
      case "GET /v1/hives": return json(200, { hives: [hiveOf(id)], shared: [] });
      case `GET /v1/hives/${id}/sessions`: return json(200, { sessions: opts.sessions.map((s) => ({ id: s })), server_time: "" });
      case `POST /v1/hives/${id}/access`: {
        const ask = (await req.json()) as Ask;
        if (ask.offline && opts.offline === false) return slotTaken();
        if (ask.offline) return json(201, grantOf(id, "s_offline", true));
        asked.push(ask);
        return opts.issue(asked.length, ask);
      }
      case "GET /v0/cameras": return json(200, []);
      case "GET /v0/health/cameras": return json(200, []);
      case "GET /healthz": return json(200, {});
      default: return json(404, { error: { code: "not_found", message: "" } });
    }
  }) as typeof fetch);
  return asked;
}

let qc: QueryClient;
const wrapper = ({ children }: { children: ReactNode }) => <QueryClientProvider client={qc}>{children}</QueryClientProvider>;
const tick = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));

beforeEach(() => { qc = new QueryClient(); resetCloudForTest(); refusalsBelongTo(null); transport.invalidateAll(); localStorage.clear(); sessionStorage.clear(); });
afterEach(async () => {
  cleanup();
  vi.useRealTimers();
  await new Promise((r) => setTimeout(r, 30)); // late requests still meet the stub
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  await i18n.changeLanguage("en");
});

describe("the client id", () => {
  it("is made once, survives a reload, and is sent next to the label, which it is not", async () => {
    const asked = cloudOf("hv_id", { sessions: [], issue: () => json(201, grantOf("hv_id", "s_1")) });
    await issueAccess("hv_id");
    vi.resetModules(); // a reload: every module anew, the same storage
    await (await import("../src/lib/access")).issueAccess("hv_id");
    const [first, second] = asked as [Ask, Ask];
    expect(first.client_id).toMatch(/^[0-9a-f]{32}$/);
    expect(second.client_id).toBe(first.client_id);
    expect(first.client).toBe(navigator.userAgent.slice(0, 120));
    localStorage.clear(); // another browser
    expect(clientID()).toMatch(/^[0-9a-f]{32}$/);
    expect(clientID()).not.toBe(first.client_id);
  });

  it("is made again when something else is stored in its place", () => {
    const id = clientID()!;
    const key = Object.keys(localStorage).find((k) => localStorage.getItem(k) === id)!;
    localStorage.setItem(key, "not an id");
    expect(clientID()).toMatch(/^[0-9a-f]{32}$/);
    expect(localStorage.getItem(key)).toBe(clientID());
  });

  it("is not sent by a browser that cannot keep it: each reload would be another client", async () => {
    const asked = cloudOf("hv_blocked", { sessions: [], issue: () => json(201, grantOf("hv_blocked", "s_1")) });
    vi.spyOn(Storage.prototype, "setItem").mockImplementation(() => { throw new DOMException("no", "SecurityError"); });
    await issueAccess("hv_blocked");
    expect(asked[0]).not.toHaveProperty("client_id");
  });
});

describe("a page that has access", () => {
  it("says of its timer that it is one, and of a person's visit that it is not", async () => {
    vi.useFakeTimers();
    const asked = cloudOf("hv_timer", { sessions: ["s_1"], issue: () => json(201, grantOf("hv_timer", "s_1")) });
    const h = hiveOf("hv_timer") as never;
    renderHook(() => useGrant(h), { wrapper });
    await tick(28 * 60_000 + 1_000);
    expect(asked.map((a) => a.renewal)).toEqual([false, true, true]);
  });

  it("goes on at home with the stored offline grant when other devices took its slot, and says nothing", async () => {
    writeOffline("hv_home", grantOf("hv_home", "s_offline", true) as never);
    const sessions = ["s_1", "s_offline"];
    const asked = cloudOf("hv_home", { home: true, sessions, issue: (n) => (n === 1 ? json(201, grantOf("hv_home", "s_1")) : slotTaken()) });
    vi.useFakeTimers({ shouldAdvanceTime: true });
    render(<App router={makeRouter(createMemoryHistory({ initialEntries: ["/hives/hv_home"] }))} queryClient={qc} />);
    const h = hiveOf("hv_home") as never;
    const { result } = renderHook(() => useGrant(h), { wrapper });
    await waitFor(() => expect(result.current.grant?.token).toBe("tok s_1"));
    sessions.shift(); // evicted
    await tick(EVICTION_POLL_MS + 1_000);
    await waitFor(() => expect(result.current.grant?.token).toBe("tok s_offline"));
    expect(result.current.evicted).toBe(false);
    expect(asked.map((a) => a.renewal)).toEqual([false, true]);
    expect(screen.queryByRole("alert")).toBeNull();
    await tick(20 * 60_000); // past the end of the lost token
    expect(result.current.grant?.token).toBe("tok s_offline");
    expect(screen.queryByRole("alert")).toBeNull();
  }, 20_000);

  it.each([["at home without a stored grant", true, false], ["away, stored grant or not", false, true]])("says so %s, and is back when a slot is free", async (_, home, stored) => {
    const id = `hv_lost_${home}`;
    if (stored) writeOffline(id, grantOf(id, "s_offline", true) as never);
    const sessions = ["s_1", "s_offline"];
    let free = false;
    const asked = cloudOf(id, { home, sessions, issue: (n) => {
      if (n > 1 && !free) return slotTaken("300");
      const s = n === 1 ? "s_1" : "s_2";
      sessions.push(s);
      return json(201, { ...grantOf(id, s), ...(stored ? {} : { role: "viewer" }) });
    } });
    vi.useFakeTimers();
    const h = hiveOf(id) as never;
    const { result } = renderHook(() => useGrant(h), { wrapper });
    await tick(1_000);
    expect(result.current.evicted).toBe(false);
    sessions.splice(0, sessions.length, "s_offline");
    await tick(EVICTION_POLL_MS + 1_000);
    expect(result.current.evicted).toBe(true);
    await tick(16 * 60_000); // the lost token is over; the limit still holds away from home
    expect(result.current.evicted).toBe(true);
    expect(result.current.canSignInLocally).toBe(false); // a recipient has no local sign-in, an owner away no LAN
    expect(result.current.grant?.token).toBe("tok s_1");
    expect(asked.length).toBeLessThanOrEqual(6); // every 5 minutes, as told
    free = true;
    await tick(5 * 60_000 + 5_000);
    expect(result.current.grant?.token).toBe("tok s_2");
    expect(result.current.evicted).toBe(false);
  });

  it.each([["was ended as well", true], ["was never fetched", false]])("offers an owner at home the hive's own sign-in when the stored grant %s, and uses it", async (_, stored) => {
    const id = `hv_both_${stored}`;
    if (stored) writeOffline(id, grantOf(id, "s_offline", true) as never);
    const sessions = ["s_1", "s_offline"];
    let free = false;
    cloudOf(id, { home: true, sessions, offline: stored, issue: (n) => {
      if (n > 1 && !free) return slotTaken("300");
      if (n > 1) sessions.push("s_2");
      return json(201, grantOf(id, n === 1 ? "s_1" : "s_2"));
    } });
    vi.useFakeTimers();
    const h = hiveOf(id) as never;
    const { result } = renderHook(() => useGrant(h), { wrapper });
    await tick(1_000);
    sessions.length = 0; // by hand, both of them
    await tick(EVICTION_POLL_MS + 5_000);
    expect(result.current).toMatchObject({ evicted: true, grant: undefined, canSignInLocally: true });

    act(() => writeLocal(id, { token: "v4.local.x", session_id: "ls_1", expires_at: new Date(Date.now() + 3_600_000).toISOString(), cameras: ["*"] } as never));
    expect(result.current).toMatchObject({ evicted: false, local: true, localSession: true, pageError: null });
    expect(result.current.grant?.token).toBe("v4.local.x");
    free = true;
    await tick(5 * 60_000 + 5_000); // the way through the cloud is back
    expect(result.current).toMatchObject({ evicted: false, localSession: false });
    expect(result.current.grant?.token).toBe("tok s_2");
  });

  it("shows that sign-in on the hive's page next to the reason", async () => {
    const sessions = ["s_1"];
    cloudOf("hv_way_in", { home: true, sessions, offline: false, issue: (n) => (n === 1 ? json(201, grantOf("hv_way_in", "s_1")) : slotTaken()) });
    vi.useFakeTimers({ shouldAdvanceTime: true });
    render(<App router={makeRouter(createMemoryHistory({ initialEntries: ["/hives/hv_way_in"] }))} queryClient={qc} />);
    await waitFor(() => expect(screen.getByTestId("quality")).toBeInTheDocument());
    expect(screen.queryByTestId("local-sign-in")).toBeNull();
    sessions.length = 0;
    await tick(EVICTION_POLL_MS + 1_000);
    expect(await screen.findByTestId("local-sign-in")).toBeInTheDocument();
    expect(screen.getByTestId("evicted")).toBeInTheDocument();
  }, 20_000);

  it("is not called ended once the cloud is gone: then the stored offline grant counts, as in any outage", async () => {
    writeOffline("hv_outage", grantOf("hv_outage", "s_offline", true) as never);
    const sessions = ["s_1", "s_offline"];
    cloudOf("hv_outage", { sessions, issue: (n) => (n === 1 ? json(201, grantOf("hv_outage", "s_1")) : slotTaken()) });
    vi.useFakeTimers();
    const h = hiveOf("hv_outage") as never;
    const { result } = renderHook(() => useGrant(h), { wrapper });
    await tick(1_000);
    sessions.shift();
    await tick(EVICTION_POLL_MS + 5_000);
    expect(result.current.evicted).toBe(true);
    act(() => reportCloud(false));
    expect(result.current.evicted).toBe(false);
    expect(result.current.grant?.token).toBe("tok s_offline");
  });

  it.each(["", "/settings"])("says why once on the hive's page%s, and not the refusal besides", async (page) => {
    const id = `hv_page${page.length}`;
    const sessions = ["s_1"];
    const asked = cloudOf(id, { sessions, issue: (n) => (n === 1 ? json(201, { ...grantOf(id, "s_1"), role: "viewer" }) : slotTaken()) });
    vi.useFakeTimers({ shouldAdvanceTime: true });
    render(<App router={makeRouter(createMemoryHistory({ initialEntries: [`/hives/${id}${page}`] }))} queryClient={qc} />);
    await waitFor(() => expect(asked).toHaveLength(1));
    await tick(1_000);
    expect(screen.queryByTestId("evicted")).toBeNull();
    sessions.length = 0;
    await tick(EVICTION_POLL_MS + 1_000);
    expect(await screen.findByTestId("evicted")).toHaveTextContent(en.live.evicted);
    await waitFor(() => expect(asked).toHaveLength(2));
    await tick(1_000);
    expect(screen.queryByText(en.errors.session_limit)).toBeNull();
  }, 20_000);

  it("asks again at once when its session is gone and a slot is free: a changed grant, a tab that slept", async () => {
    vi.useFakeTimers();
    const sessions: string[] = ["s_1"];
    let next = "s_1";
    const asked = cloudOf("hv_changed", { sessions, issue: () => { sessions.splice(0, sessions.length, next); return json(201, { ...grantOf("hv_changed", next), role: "viewer" }); } });
    const h = hiveOf("hv_changed") as never;
    const seen: boolean[] = [];
    const { result } = renderHook(() => { const g = useGrant(h); seen.push(g.evicted); return g; }, { wrapper });
    await tick(1_000);
    sessions.length = 0;
    next = "s_2"; // the owner changed the grant: that session was revoked
    await tick(EVICTION_POLL_MS + 1_000);
    expect(asked).toHaveLength(2);
    expect(result.current.grant?.token).toBe("tok s_2");
    sessions.length = 0; // ran out while the tab slept: the same session is back
    await tick(EVICTION_POLL_MS + 1_000);
    expect(asked).toHaveLength(3);
    expect(result.current.grant?.session_id).toBe("s_2");
    expect(result.current.evicted).toBe(false); // not until the next look at the list
  });
});

describe("signing out", () => {
  it.each(["by hand", "by the cloud"])("%s leaves no offline grant for the next account in this browser, and keeps the client id", async (how) => {
    writeOffline("hv_out", grantOf("hv_out", "s_offline", true) as never);
    writeOffline("hv_two", grantOf("hv_two", "s_offline", true) as never);
    localStorage.setItem("camhive.theme", "dark");
    const id = clientID();
    let me: Response | null = null;
    cloudOf("hv_out", { sessions: [], issue: () => slotTaken(), me: () => me?.clone() ?? json(200, { id: "acc_1", email: "anna@example.de", locale: "en", totp_enabled: false, created_at: "" }) });
    const { result } = renderHook(() => ({ me: useMe(), signOut: useSignOut() }), { wrapper });
    await waitFor(() => expect(result.current.me.data?.id).toBe("acc_1"));
    expect(readOffline("hv_out")).not.toBeNull();
    if (how === "by hand") await act(() => result.current.signOut());
    else {
      me = json(401, { error: { code: "unauthenticated", message: "" } });
      await act(() => qc.invalidateQueries({ queryKey: ["me"] }));
    }
    expect(readOffline("hv_out")).toBeNull();
    expect(readOffline("hv_two")).toBeNull();
    expect(localStorage.getItem("camhive.theme")).toBe("dark");
    expect(clientID()).toBe(id);
  });
});
