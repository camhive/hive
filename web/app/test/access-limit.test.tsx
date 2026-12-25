// The cloud limits issuing access per account and hive (#189): what one page
// asks for (the numbers behind TestNormalUseNeverMeetsTheAccessLimit in
// internal/cloud/httpapi), and what the app does when it is refused.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, renderHook, screen, waitFor, within } from "@testing-library/react";
import { createMemoryHistory } from "@tanstack/react-router";
import { QueryClient, QueryClientProvider, focusManager } from "@tanstack/react-query";
import type { ReactNode } from "react";
import { App } from "../src/App";
import { makeRouter } from "../src/router";
import { transport } from "../src/lib/transport";
import { resetCloudForTest } from "../src/lib/cloud";
import { accessRefused, issueAccess, refusalsBelongTo, useAccess } from "../src/lib/access";
import { useMe, useSignOut } from "../src/lib/session";
import { OFFLINE_REFRESH_MS, readOffline, useKeepOfflineGrant, writeOffline } from "../src/lib/offline";
import { useGrant } from "../src/lib/useGrant";
import i18n from "../src/i18n";

const json = (status: number, body: unknown, headers: Record<string, string> = {}) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json", ...headers } });
const hiveOf = (id: string) => ({ id, name: "Home", status: "active", online: true, claimed_at: "2026-11-09T00:00:00Z", capabilities: [], lan: { host: `${id}.h.camhive.app`, port: 16017, addrs: ["192.168.1.20"], cert_issuer: "letsencrypt" }, relay_host: `${id}.relay.camhive.app` });
const grantOf = (id: string, offline: boolean) => ({ token: offline ? "off" : "on", session_id: "s", expires_at: new Date(Date.now() + (offline ? 7 * 86_400_000 : 900_000)).toISOString(), offline, role: "owner", cameras: ["*"], hive: hiveOf(id), quality: "full", ice_servers: [] });
const refusal = (headers: Record<string, string> = { "Retry-After": "90" }) => json(429, { error: { code: "rate_limited", message: "" } }, headers);

/** Answers like the cloud for hive `id`; `access` decides on each request for access. Returns the requests for access, "online" or "offline". */
function stub(id: string, access: (n: number, offline: boolean) => Response | Promise<Response>, more: { alive?: boolean; cameras?: unknown[]; capabilities?: string[]; me?: () => Response | Promise<Response> | undefined } = {}) {
  const asked: string[] = [];
  vi.stubGlobal("fetch", (async (input: RequestInfo | URL, init?: RequestInit) => {
    const req = new Request(input, init);
    const u = new URL(req.url);
    switch (`${req.method} ${u.pathname}`) {
      case "POST /v1/auth/logout": return new Response(null, { status: 204 });
      case "GET /v1/me": return (await more.me?.()) ?? json(200, { id: "acc_1", email: "anna@example.de", locale: "en", totp_enabled: false, created_at: "2026-11-09T00:00:00Z" });
      case "GET /v1/hives": return json(200, { hives: [{ ...hiveOf(id), capabilities: more.capabilities ?? [] }], shared: [] });
      case `GET /v1/hives/${id}/sessions`: return json(200, { sessions: more.alive === false ? [] : [{ id: "s" }], server_time: "" });
      case "GET /v0/hive/updates": return json(200, { updates: "automatic", update_window: "02:00-05:00", update_channel: "stable", running: "0.1.6", supported: true });
      case `POST /v1/hives/${id}/access`: {
        const { offline } = (await req.json()) as { offline: boolean };
        asked.push(offline ? "offline" : "online");
        return access(asked.length, offline);
      }
      case "GET /v0/cameras": return json(200, more.cameras ?? []);
      case "GET /v0/health/cameras": return json(200, []);
      case "GET /healthz": return json(200, {});
      default: return json(404, { error: { code: "not_found", message: "" } });
    }
  }) as typeof fetch);
  return asked;
}

const wrapper = ({ children }: { children: ReactNode }) => <QueryClientProvider client={qc}>{children}</QueryClientProvider>;
let qc: QueryClient;
let hives = 0;

beforeEach(() => { qc = new QueryClient(); resetCloudForTest(); refusalsBelongTo(null); transport.invalidateAll(); localStorage.clear(); });
afterEach(async () => {
  cleanup();
  focusManager.setFocused(undefined);
  vi.useRealTimers();
  await new Promise((r) => setTimeout(r, 30)); // late requests still meet the stub
  vi.unstubAllGlobals();
  await i18n.changeLanguage("en");
});

function open(path: string) {
  const router = makeRouter(createMemoryHistory({ initialEntries: [path] }));
  render(<App router={router} queryClient={qc} />);
  return router;
}

describe("what a page asks for", () => {
  it("is one token, and one offline token on the first load of the day, however one moves between the hive's pages", async () => {
    const asked = stub("hv_load", (_, offline) => json(201, grantOf("hv_load", offline)));
    const router = open("/hives/hv_load");
    await waitFor(() => expect(asked).toEqual(["online", "offline"]));
    for (const page of ["settings", "sharing", "activity"]) {
      await act(() => router.navigate({ to: `/hives/hv_load/${page}` }));
      await screen.findByText("Home", { selector: "h1" });
    }
    await new Promise((r) => setTimeout(r, 50));
    expect(asked).toEqual(["online", "offline"]);
    cleanup(); // a reload: a new page, the same browser
    qc = new QueryClient();
    open("/hives/hv_load");
    await waitFor(() => expect(asked).toHaveLength(3));
    await new Promise((r) => setTimeout(r, 50));
    expect(asked).toEqual(["online", "offline", "online"]);
  });
});

// Viewing at home never depends on the cloud, a refusal of the cloud included.
describe("at home with a refused request for access", () => {
  it("the page works with the stored offline grant, on the way the hive answers, and stays so while the app asks again", async () => {
    writeOffline("hv_home", grantOf("hv_home", true) as never);
    let answer = () => refusal({ "Retry-After": "5" });
    const asked = stub("hv_home", async () => { await new Promise((r) => setTimeout(r, 50)); return answer(); }, { alive: true });
    const shown: (string | undefined)[] = [];
    const home = hiveOf("hv_home") as never;
    const { result } = renderHook(() => { const g = useGrant(home); shown.push(g.grant?.token); return g; }, { wrapper });
    await waitFor(() => expect(result.current.grant?.token).toBe("off"));
    expect(result.current.access.isError).toBe(true); // the page says so, once
    expect(result.current.local).toBe(false); // the cloud is there: the path decides, not "local mode"
    await waitFor(() => expect(asked).toHaveLength(2), { timeout: 8000 });
    answer = () => json(201, grantOf("hv_home", false));
    await waitFor(() => expect(result.current.grant?.token).toBe("on"), { timeout: 8000 });
    expect(result.current.access.isError).toBe(false);
    expect(accessRefused("hv_home")).toBe(false);
    expect(shown.slice(shown.indexOf("off"))).not.toContain(undefined); // never dropped, so the picture never stops
  }, 20_000);

  it.each([["the stored offline grant", true, "off", false], ["the hive's own sign-in", false, undefined, true]])("a refused renewal keeps the online token while it is good; then comes %s", async (_, stored, token, signIn) => {
    vi.useFakeTimers();
    const id = `hv_renewal_${stored}`;
    if (stored) writeOffline(id, grantOf(id, true) as never);
    stub(id, (n, offline) => (n === 1 && !offline ? json(201, { ...grantOf(id, false), role: "viewer" }) : refusal({ "Retry-After": "60" })), { alive: true });
    const h = hiveOf(id) as never;
    const { result } = renderHook(() => useGrant(h), { wrapper });
    await act(() => vi.advanceTimersByTimeAsync(14 * 60_000 + 500));
    expect(result.current.access.isError).toBe(true);
    expect(result.current.grant?.token).toBe("on");
    expect(result.current.accessError).toBeNull();
    await act(() => vi.advanceTimersByTimeAsync(2 * 60_000));
    expect(result.current.grant?.token).toBe(token);
    expect(result.current.canSignInLocally).toBe(signIn);
  });

  it("any other failed renewal is still a panel's error", async () => {
    vi.useFakeTimers();
    stub("hv_500", (n) => (n === 1 ? json(201, { ...grantOf("hv_500", false), role: "viewer" }) : json(500, { error: { code: "internal", message: "" } })));
    const h = hiveOf("hv_500") as never;
    const { result } = renderHook(() => useGrant(h), { wrapper });
    await act(() => vi.advanceTimersByTimeAsync(14 * 60_000 + 3_000));
    expect(result.current.accessError).toMatchObject({ code: "internal" });
  });

  it("shows the cameras next to the refusal", async () => {
    writeOffline("hv_view", grantOf("hv_view", true) as never);
    const asked = stub("hv_view", () => refusal(), { alive: true, cameras: [{ id: "cam_1", name: "Door", group: "", enabled: false, source: { kind: "rtsp", address: "" }, streams: {}, created_at: "", updated_at: "" }] });
    open("/hives/hv_view");
    expect(await screen.findByText("Door")).toBeInTheDocument();
    expect(screen.getAllByText("Slow down a little.")).toHaveLength(1);
    expect(screen.queryByTestId("local-mode")).toBeNull();
    expect(screen.queryByTestId("evicted")).toBeNull();
    expect(asked).toEqual(["online"]);
  });

  it("the fallback does not wait for /me: a refusal that comes first counts for whoever is signed in", async () => {
    writeOffline("hv_first", grantOf("hv_first", true) as never);
    let signedIn!: () => void;
    const me = new Promise<undefined>((r) => { signedIn = () => r(undefined); });
    const asked = stub("hv_first", () => refusal(), { alive: true, me: () => me as never });
    const home = hiveOf("hv_first") as never;
    const { result } = renderHook(() => ({ me: useMe(), g: useGrant(home) }), { wrapper });
    await waitFor(() => expect(result.current.g.grant?.token).toBe("off"));
    expect(result.current.me.data).toBeUndefined();
    signedIn();
    await waitFor(() => expect(result.current.me.data?.id).toBe("acc_1"));
    expect(accessRefused("hv_first")).toBe(true);
    expect(result.current.g.grant?.token).toBe("off");
    await expect(issueAccess("hv_first")).rejects.toMatchObject({ code: "rate_limited" });
    expect(asked).toHaveLength(1);
  });

  it("without any grant an open settings panel waits, and the page alone says why", async () => {
    stub("hv_panel", () => refusal(), { alive: true, capabilities: ["updates"] });
    open("/hives/hv_panel/settings");
    const section = await screen.findByRole("region", { name: "Updates" });
    await act(async () => within(section).getByRole("button", { name: "Manage updates…" }).click());
    expect(await within(section).findByText("…")).toBeInTheDocument();
    expect(within(section).queryByRole("alert")).toBeNull();
    expect(screen.getAllByText("Slow down a little.")).toHaveLength(1);
  });

  it.each([["none is stored", false], ["the stored one was revoked by the same loop", true]])("offers the hive's own sign-in when %s", async (_, stored) => {
    const id = `hv_sign_${stored}`;
    if (stored) writeOffline(id, grantOf(id, true) as never);
    stub(id, () => refusal(), { alive: false });
    open(`/hives/${id}`);
    expect(await screen.findByTestId("local-sign-in")).toBeInTheDocument();
    expect(screen.getAllByText("Slow down a little.")).toHaveLength(1);
    expect(screen.queryByTestId("evicted")).toBeNull();
  });

  it("a refused renewal leaves an open settings row alone while the token is good, then the offline grant takes over", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const id = "hv_row";
    writeOffline(id, grantOf(id, true) as never);
    const asked = stub(id, (n) => (n === 1 ? json(201, grantOf(id, false)) : refusal({ "Retry-After": "60" })), { alive: true, capabilities: ["updates"] });
    open(`/hives/${id}/settings`);
    const section = await screen.findByRole("region", { name: "Updates" });
    await act(async () => within(section).getByRole("button", { name: "Manage updates…" }).click());
    expect(await within(section).findByLabelText("Channel")).toBeInTheDocument();
    await act(() => vi.advanceTimersByTimeAsync(14 * 60_000 + 500));
    expect(asked).toHaveLength(2);
    expect(await screen.findAllByText("Slow down a little.")).toHaveLength(1); // the page says so, the row does not
    expect(within(section).getByLabelText("Channel")).toBeInTheDocument();
    await act(() => vi.advanceTimersByTimeAsync(3 * 60_000)); // the online token is over
    expect(within(section).getByLabelText("Channel")).toBeInTheDocument();
    expect(screen.getAllByText("Slow down a little.")).toHaveLength(1);
  }, 20_000);
});

describe("a refused request for access", () => {
  it.each([["en", "Slow down a little."], ["de", "Etwas langsamer, bitte."]])("is shown once in %s, and no page asks again before the stated time", async (lang, text) => {
    await i18n.changeLanguage(lang);
    const id = `hv_page_${lang}`;
    const asked = stub(id, () => refusal());
    const router = open(`/hives/${id}`);
    expect(await screen.findAllByText(text)).toHaveLength(1);
    await new Promise((r) => setTimeout(r, 1500)); // past react-query's first retry
    expect(asked).toHaveLength(1);
    for (const page of [`/hives/${id}/settings`, `/hives/${id}`]) {
      await act(() => router.navigate({ to: page }));
      expect(await screen.findAllByText(text)).toHaveLength(1);
    }
    expect(asked).toHaveLength(1);
  });

  it("is repeated by itself when the stated time is over, and then the page has its token", async () => {
    vi.useFakeTimers();
    const asked = stub("hv_wait", (n) => (n < 3 ? refusal() : json(201, grantOf("hv_wait", false))));
    const { result } = renderHook(() => useAccess("hv_wait"), { wrapper });
    await act(() => vi.advanceTimersByTimeAsync(89_000));
    expect(asked).toHaveLength(1);
    expect(result.current.isError).toBe(true);
    await act(() => vi.advanceTimersByTimeAsync(3_000));
    expect(asked).toHaveLength(2); // refused again: another 90 s
    await act(() => vi.advanceTimersByTimeAsync(87_000));
    expect(asked).toHaveLength(2);
    await act(() => vi.advanceTimersByTimeAsync(5_000));
    expect(asked).toHaveLength(3);
    expect(result.current.data?.token).toBe("on");
    expect(result.current.isError).toBe(false);
  });

  it("does not become a loop when a renewal is refused and the token runs out", async () => {
    vi.useFakeTimers();
    const asked = stub("hv_renew", (n) => (n === 1 ? json(201, grantOf("hv_renew", false)) : refusal({ "Retry-After": "60" })));
    const { result } = renderHook(() => useAccess("hv_renew"), { wrapper });
    await act(() => vi.advanceTimersByTimeAsync(14 * 60_000 + 100));
    expect(asked).toHaveLength(2);
    expect(result.current.data?.token).toBe("on"); // still good for a minute
    await act(() => vi.advanceTimersByTimeAsync(10 * 60_000));
    expect(asked.length).toBeGreaterThan(8);
    expect(asked.length).toBeLessThanOrEqual(12); // once a minute, not every 5 s twice
  });

  it("waits a minute when the answer does not say how long", async () => {
    vi.useFakeTimers();
    const asked = stub("hv_mute", () => refusal({}));
    renderHook(() => useAccess("hv_mute"), { wrapper });
    await act(() => vi.advanceTimersByTimeAsync(59_000));
    expect(asked).toHaveLength(1);
    await act(() => vi.advanceTimersByTimeAsync(3_000));
    expect(asked).toHaveLength(2);
  });

  it("for the offline token alone is quiet: no error, the stored grant stays, the page keeps its online token", async () => {
    const old = { ...grantOf("hv_off", true), token: "yesterday" };
    writeOffline("hv_off", old as never, Date.now() - OFFLINE_REFRESH_MS - 1);
    const asked = stub("hv_off", (_, offline) => (offline ? refusal({ "Retry-After": "3600" }) : json(201, grantOf("hv_off", false))));
    const router = open("/hives/hv_off");
    await waitFor(() => expect(asked).toEqual(["online", "offline"]));
    for (const page of ["settings", "", "settings"]) {
      await act(() => router.navigate({ to: `/hives/hv_off/${page}` }));
      await screen.findByText("Home", { selector: "h1" });
    }
    await new Promise((r) => setTimeout(r, 50));
    expect(asked).toEqual(["online", "offline"]);
    expect(screen.queryByRole("alert")).toBeNull();
    expect(readOffline("hv_off")?.token).toBe("yesterday");
    await issueAccess("hv_off");
    expect(asked).toEqual(["online", "offline", "online"]);
  });

  it("is asked for again later, in ten minutes at the most", async () => {
    vi.useFakeTimers();
    const asked = stub("hv_later", () => refusal({ "Retry-After": "3600" }));
    const visit = async () => {
      const { unmount } = renderHook(() => useKeepOfflineGrant("hv_later", true, true));
      await act(() => vi.advanceTimersByTimeAsync(20));
      unmount();
    };
    await visit();
    await vi.advanceTimersByTimeAsync(9 * 60_000);
    await visit();
    expect(asked).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(60_000);
    await visit();
    expect(asked).toHaveLength(2);
  });

  it.each([["0", 5], ["1", 5], ["99999999999", 600], ["1.5", 60], ["60abc", 60], ["-5", 60], ["Wed, 21 Oct 2026 07:28:00 GMT", 60]])("with Retry-After %s waits %i s", async (header, seconds) => {
    vi.useFakeTimers();
    const id = `hv_after_${++hives}`;
    const asked = stub(id, () => refusal({ "Retry-After": header }));
    renderHook(() => useAccess(id), { wrapper });
    await act(() => vi.advanceTimersByTimeAsync(seconds * 1000 - 500));
    expect(asked).toHaveLength(1);
    await act(() => vi.advanceTimersByTimeAsync(2_000));
    expect(asked).toHaveLength(2);
  });

  it.each(["signs out", "is signed out by the cloud", "is replaced by another sign-in"])("is not inherited by the next account in the same tab when the first %s", async (how) => {
    const id = `hv_two_${++hives}`;
    let me: Response | null = null; // null: anna is signed in
    const asked = stub(id, () => refusal(), { me: () => me?.clone() });
    const { result } = renderHook(() => ({ me: useMe(), signOut: useSignOut() }), { wrapper });
    await waitFor(() => expect(result.current.me.data?.id).toBe("acc_1"));
    for (let i = 0; i < 2; i++) await expect(issueAccess(id)).rejects.toMatchObject({ code: "rate_limited", status: 429 });
    await act(() => qc.invalidateQueries({ queryKey: ["me"] })); // the same account again: nothing changes
    await expect(issueAccess(id)).rejects.toMatchObject({ code: "rate_limited" });
    expect(asked).toHaveLength(1);
    if (how === "signs out") await act(() => result.current.signOut());
    else {
      me = how === "is signed out by the cloud" ? json(401, { error: { code: "unauthenticated", message: "" } }) : json(200, { id: "acc_2", email: "ben@example.de", locale: "en", totp_enabled: false, created_at: "" });
      await act(() => qc.invalidateQueries({ queryKey: ["me"] }));
    }
    await expect(issueAccess(id)).rejects.toMatchObject({ code: "rate_limited" });
    expect(asked).toHaveLength(2);
  });

  it("is repeated soon after a tab comes back whose wait ended in the background", async () => {
    vi.useFakeTimers();
    const asked = stub("hv_back", () => refusal());
    const { rerender } = renderHook(() => useAccess("hv_back"), { wrapper });
    await act(() => vi.advanceTimersByTimeAsync(1_000));
    focusManager.setFocused(false);
    await act(() => vi.advanceTimersByTimeAsync(100_000));
    expect(asked).toHaveLength(1); // a hidden tab does not ask
    rerender();
    focusManager.setFocused(true);
    await act(() => vi.advanceTimersByTimeAsync(2_000));
    expect(asked).toHaveLength(2);
  });

  it("leaves other failures their one quick second try", async () => {
    vi.useFakeTimers();
    const asked = stub("hv_fail", (n) => (n === 1 ? json(500, { error: { code: "internal", message: "" } }) : json(201, grantOf("hv_fail", false))));
    const { result } = renderHook(() => useAccess("hv_fail"), { wrapper });
    await act(() => vi.advanceTimersByTimeAsync(2_000));
    expect(asked).toHaveLength(2);
    expect(result.current.data?.token).toBe("on");
    const broken = stub("hv_broken", () => json(500, { error: { code: "internal", message: "" } }));
    renderHook(() => useAccess("hv_broken"), { wrapper });
    await act(() => vi.advanceTimersByTimeAsync(30_000));
    expect(broken).toHaveLength(2);
  });
});
