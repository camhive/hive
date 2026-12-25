import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createMemoryHistory } from "@tanstack/react-router";
import { QueryClient } from "@tanstack/react-query";
import type { CameraHealth, HiveCamera, NotConnected } from "@camhive/api";
import { App } from "../src/App";
import { makeRouter } from "../src/router";
import { transport } from "../src/lib/transport";
import { isOffline } from "../src/lib/cameraOffline";
import { resetCloudForTest } from "../src/lib/cloud";
import i18n from "../src/i18n";
import de from "../src/i18n/de.json";
import en from "../src/i18n/en.json";

const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
const hive = { id: "hv_1", name: "Home", status: "active", online: true, claimed_at: "2026-11-09T00:00:00Z", version: "0.1.13", capabilities: ["camera.care"],
  lan: { host: "hv_1.h.camhive.app", port: 16017, addrs: ["192.168.1.20"], cert_issuer: "letsencrypt" }, relay_host: "hv_1.relay.camhive.app" };
const since = "2026-12-23T18:05:00Z";
const attempt = "2026-12-23T18:42:10Z";
const clock = (iso: string, lang = "en") => new Date(iso).toLocaleTimeString(lang, { hour: "2-digit", minute: "2-digit" });
const date = (iso: string, lang = "en") => new Date(iso).toLocaleString(lang, { dateStyle: "short", timeStyle: "short" });

/** One camera whose main stream the hive says is offline, for this reason. */
type Door = { reason?: string; network?: "local" | "routed"; enabled?: boolean; online?: boolean; degraded?: boolean; health?: "missing"; role?: string; inClear?: { main?: boolean; sub?: boolean } };

function stub(door: Door) {
  const main = { stream: "main", online: !!door.online, since, ...(door.reason ? { not_connected: { reason: door.reason as NotConnected["reason"], last_attempt: attempt } } : {}), login_in_clear: door.inClear?.main };
  const sub = { stream: "sub", online: !!door.online, since, login_in_clear: door.inClear?.sub };
  const health: CameraHealth[] = door.health === "missing" ? [] : [{ camera: "cam_1", enabled: door.enabled ?? true, online: !!door.online, streams: door.inClear ? { main, sub } : { main } }];
  vi.stubGlobal("fetch", (async (input: RequestInfo | URL, init?: RequestInit) => {
    const req = new Request(input, init);
    const u = new URL(req.url);
    if (u.host === "hv_1.h.camhive.app:16017") {
      switch (`${req.method} ${u.pathname}`) {
        case "GET /healthz": return json(200, { status: "ok" });
        case "GET /v0/cameras": return json(200, [{ id: "cam_1", name: "Door", group: "", enabled: door.enabled ?? true, network: door.network, source: { kind: "rtsp", address: "rtsp://10.0.2.9/x" }, streams: {}, created_at: since, updated_at: since }]);
        case "GET /v0/health/cameras": return json(200, health);
        case "GET /v0/cameras/cam_1/care": return json(200, { camera: "cam_1", checked_at: since, degraded: !!door.degraded, since, reasons: door.degraded ? [{ reason: "clock_drift", suggestion: "" }] : [],
          signals: { streams: [], missing_s: 0, late_s: 0, reconnects_hour: 0, reconnects_24h: 0, clock_drift_s: 90, clock_checked_at: since, offline_minutes: [], pattern_hours: [], stream_change: null }, thresholds: {} });
        case "GET /v0/cameras/cam_1/ptz": return json(200, { supported: false });
        default: return json(404, { code: "not_found", message: "" });
      }
    }
    switch (`${req.method} ${u.pathname}`) {
      case "GET /v1/me": return json(200, { id: "acc_1", email: "anna@example.de", locale: "en", totp_enabled: false, created_at: since });
      case "GET /v1/hives": return json(200, { hives: [hive], shared: [] });
      case "POST /v1/hives/hv_1/access": return json(201, { token: "tok", session_id: "s_1", expires_at: new Date(Date.now() + 900_000).toISOString(), offline: false, role: door.role ?? "owner", cameras: ["*"], hive, quality: "full", ice_servers: [] });
      case "GET /v1/hives/hv_1/sessions": return json(200, { sessions: [{ id: "s_1", account_id: "acc_1", kind: "online", client: "web", issued_at: "", expires_at: "", mine: true }], server_time: "" });
      default: return json(404, { error: { code: "not_found", message: "" } });
    }
  }) as typeof fetch);
}

function mount(path = "/hives/hv_1") {
  transport.invalidateAll();
  const router = makeRouter(createMemoryHistory({ initialEntries: [path] }));
  render(<App router={router} queryClient={new QueryClient({ defaultOptions: { queries: { retry: false } } })} />);
  return userEvent.setup();
}

const opened = async () => within(await screen.findByTestId("camera-detail"));

beforeEach(() => { resetCloudForTest(); localStorage.clear(); });
afterEach(async () => { cleanup(); await new Promise((r) => setTimeout(r, 30)); vi.unstubAllGlobals(); await i18n.changeLanguage("en"); });

describe("why a camera is offline (#194)", () => {
  it.each([
    ["unreachable", "The camera does not answer at its address.", "Check the camera's power and network"],
    ["login_refused", "The camera refuses the login.", "Enter the camera's login again"],
    ["login_downgrade", "The camera now asks for its password unencrypted, which it did not do before. The hive does not send it.", "Check that the device at this address is still your camera."],
    ["stream_missing", "The camera does not have this stream.", "Check the stream URL"],
    ["redirect", "The camera refers the hive to another address.", "The hive does not follow, so that the camera's login goes nowhere else."],
    ["no_video", "The hive reaches the camera but gets no video.", "Restart the camera"],
    ["engine", "The hive cannot take the camera's video at the moment.", "This is not the camera's fault"],
    ["unknown", "The hive could not tell why.", "The hive's log has what the camera answered"],
    ["brand_new_reason", "The hive could not tell why.", "The hive's log has what the camera answered"],
    ["constructor", "The hive could not tell why.", "The hive's log has what the camera answered"],
  ])("the opened camera says what happened, what to do and when the hive last tried: %s", async (reason, what, todo) => {
    stub({ reason });
    mount("/hives/hv_1?camera=cam_1");
    const why = await (await opened()).findByTestId("camera-offline");
    expect(why).toHaveTextContent(what);
    expect(why).toHaveTextContent(todo);
    expect(why).toHaveTextContent(`Last attempt at ${clock(attempt)}.`);
    expect((await opened()).getByTestId("tile-status")).toHaveTextContent("Camera offline");
  });

  it("a tile names the reason only, and the list the reason and what to do", async () => {
    stub({ reason: "login_refused" });
    const user = mount();
    const tile = await screen.findByTestId("tile");
    expect(await within(tile).findByTestId("camera-offline")).toHaveTextContent(/^The camera refuses the login\.$/);
    await user.click(screen.getByRole("button", { name: "List" }));
    const why = within(await screen.findByTestId("camera")).getByTestId("camera-offline");
    expect(why).toHaveTextContent("The camera refuses the login. Enter the camera's login again");
  });

  it("a camera in another network: the hive must be allowed to reach it and does not look for it there", async () => {
    stub({ reason: "unreachable", network: "routed" });
    const user = mount("/hives/hv_1?camera=cam_1");
    const why = await (await opened()).findByTestId("camera-offline");
    expect(why).toHaveTextContent("a router or firewall between the networks must let the hive reach it");
    expect(why).toHaveTextContent("The hive does not look for this camera in the other network");
    await user.click(screen.getByRole("button", { name: "Close camera" }));
    await user.click(screen.getByRole("button", { name: "List" }));
    expect(within(await screen.findByTestId("camera")).getByTestId("camera-offline")).toHaveTextContent("The hive does not look for this camera in the other network");
  });

  it.each([["a camera in the hive's own network", { reason: "unreachable", network: "local" }], ["the hive's own trouble", { reason: "engine", network: "routed" }],
    ["a camera that refuses the login there", { reason: "login_refused", network: "routed" }], ["one without the stream", { reason: "stream_missing", network: "routed" }], ["one that refers elsewhere", { reason: "redirect", network: "routed" }], ["one that sends no video", { reason: "no_video", network: "routed" }]] as [string, Door][])("says nothing about another network for %s", async (_, door) => {
    stub(door);
    mount("/hives/hv_1?camera=cam_1");
    expect(await (await opened()).findByTestId("camera-offline")).not.toHaveTextContent(/network must|other network/);
  });

  it("a camera in another network that is offline for an unknown reason may have a new address", async () => {
    stub({ reason: "unknown", network: "routed" });
    mount("/hives/hv_1?camera=cam_1");
    expect(await (await opened()).findByTestId("camera-offline")).toHaveTextContent("The hive does not look for this camera in the other network");
  });

  it.each(["operator", "viewer"])("sends a person who cannot edit the camera to its owner: %s", async (role) => {
    stub({ reason: "unreachable", network: "routed", role });
    const user = mount("/hives/hv_1?camera=cam_1");
    const words = `The camera does not answer at its address. If it stays, ask the owner of the hive to look into it. Last attempt at ${clock(attempt)}.`.replaceAll(" ", "");
    const said = (el: HTMLElement) => el.textContent?.replaceAll(" ", "");
    expect(said(await (await opened()).findByTestId("camera-offline"))).toBe(words);
    await user.click(screen.getByRole("button", { name: "Close camera" }));
    await user.click(screen.getByRole("button", { name: "List" }));
    expect(said(within(await screen.findByTestId("camera")).getByTestId("camera-offline"))).toBe(words);
  });

  it("a hive that gives no reason: a camera in another network still gets the hint, another one only its state", async () => {
    stub({ network: "routed" });
    mount("/hives/hv_1?camera=cam_1");
    expect(await (await opened()).findByTestId("camera-offline")).toHaveTextContent(/^The hive does not look for this camera in the other network/);
    cleanup();
    stub({ network: "routed" });
    mount();
    expect(await within(await screen.findByTestId("tile")).findByText("Camera offline")).toBeInTheDocument();
    expect(screen.queryByTestId("camera-offline")).toBeNull();
    cleanup();
    stub({ network: "local" });
    mount("/hives/hv_1?camera=cam_1");
    expect(await (await opened()).findByText("Camera offline")).toBeInTheDocument();
    expect(screen.queryByTestId("camera-offline")).toBeNull();
  });

  it.each([["online", { online: true, reason: "unreachable" }], ["switched off", { enabled: false, reason: "unreachable" }]] as [string, Door][])("gives no reason for a camera that is %s", async (_, door) => {
    stub(door);
    mount("/hives/hv_1?camera=cam_1");
    await opened();
    await new Promise((r) => setTimeout(r, 50));
    expect(screen.queryByTestId("camera-offline")).toBeNull();
  });
});

describe("the health line of an offline camera (#194)", () => {
  it("says since when it is offline, not that no problems were seen", async () => {
    stub({ reason: "unreachable" });
    mount("/hives/hv_1?camera=cam_1");
    const line = await screen.findByTestId("camera-care");
    expect(line).toHaveTextContent(`Camera health: Offline since ${date(since)}`);
    expect(line).not.toHaveTextContent("No problems seen");
  });

  it("keeps what the hive saw before", async () => {
    stub({ reason: "unreachable", degraded: true });
    mount("/hives/hv_1?camera=cam_1");
    expect(await screen.findByTestId("camera-care")).toHaveTextContent("The camera's clock is 90 s off.");
  });

  it("sees no problems only in a camera that is online, and says nothing while it does not know", async () => {
    stub({ online: true });
    mount("/hives/hv_1?camera=cam_1");
    expect(await screen.findByTestId("camera-care")).toHaveTextContent("No problems seen.");
    cleanup();
    stub({ health: "missing" });
    mount("/hives/hv_1?camera=cam_1");
    await opened();
    await new Promise((r) => setTimeout(r, 50));
    expect(screen.queryByTestId("camera-care")).toBeNull();
  });
});

describe("a camera that takes its login unencrypted (#248)", () => {
  it.each([["its main stream", { main: true }], ["its sub stream", { sub: true }]])("tells the owner what it means and what to do: %s", async (_, inClear) => {
    stub({ online: true, inClear });
    mount("/hives/hv_1?camera=cam_1");
    const line = await (await opened()).findByTestId("login-in-clear");
    expect(line).toHaveTextContent("This camera takes its login only unencrypted: a device in your network that can read the traffic can read the password.");
    expect(line).toHaveTextContent("set RTSP authentication to Digest");
    expect(line).toHaveTextContent("a password that you use nowhere else");
  });

  it.each([["a camera that takes it encrypted", { online: true, inClear: {} }], ["a person who is not the owner", { online: true, inClear: { main: true }, role: "viewer" }]] as [string, Door][])("says nothing for %s", async (_, door) => {
    stub(door);
    mount("/hives/hv_1?camera=cam_1");
    await screen.findByTestId("camera-care");
    expect(screen.queryByTestId("login-in-clear")).toBeNull();
  });
});

describe("German and completeness (#194)", () => {
  it("speaks German", async () => {
    await i18n.changeLanguage("de");
    stub({ reason: "stream_missing" });
    mount("/hives/hv_1?camera=cam_1");
    const why = await (await opened()).findByTestId("camera-offline");
    expect(why).toHaveTextContent("Die Kamera hat diesen Stream nicht.");
    expect(why).toHaveTextContent(`Letzter Versuch um ${clock(attempt, "de")}.`);
    expect(await screen.findByTestId("camera-care")).toHaveTextContent(`Offline seit ${date(since, "de")}`);
  });

  it("knows nothing of a camera the hive has not told about", () => {
    expect(isOffline({ enabled: true } as HiveCamera, undefined)).toBe(false);
  });

  it("has a sentence and an advice in both languages for every reason of the hive", () => {
    const reasons = ["unreachable", "login_refused", "login_downgrade", "stream_missing", "redirect", "no_video", "engine", "unknown"] satisfies NotConnected["reason"][];
    for (const { cameraOffline: words } of [en, de]) {
      expect(Object.keys(words.reason).sort()).toEqual([...reasons].sort());
      expect(Object.keys(words.advice).sort()).toEqual([...reasons, "unreachable_routed", "not_owner"].sort());
    }
  });
});
