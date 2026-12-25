import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { resetCloudForTest } from "../src/lib/cloud";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createMemoryHistory } from "@tanstack/react-router";
import { QueryClient } from "@tanstack/react-query";
import { App } from "../src/App";
import { makeRouter } from "../src/router";
import { formatLimit } from "../src/lib/plan";
import { checkSupportUrl } from "../src/lib/support";

const SUPPORT = "https://pay.example/camhive";

beforeEach(() => { resetCloudForTest(); localStorage.clear(); });

const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });

// The seed plans as the cloud serves them (internal/entitlements/plans.go, ADR-0028).
const tiers = [
  { id: "free", name: "Free", currency: "EUR", price_month_cents: 0, price_year_cents: 0, entitlements: { "hives.max": 3, "members.max": 4, "shares.max": 5, "sessions.concurrent": 4, "remote.quality": "full", "export.remote_per_day": -1, "export.max_minutes": 60, "export.api": false, "notify.channels": "all", "notify.devices": 5, "analytics.level": "full", "ptz.enabled": true, "updates.early_access": false } },
  { id: "supporter", name: "Supporter", currency: "EUR", price_month_cents: 0, price_year_cents: 0, entitlements: { "hives.max": 10, "members.max": 14, "shares.max": 15, "sessions.concurrent": 10, "remote.quality": "full", "export.remote_per_day": -1, "export.max_minutes": -1, "export.api": true, "notify.channels": "all", "notify.devices": 20, "analytics.level": "full", "ptz.enabled": true, "updates.early_access": true } },
];

function stub() {
  const state = { promos: [] as string[], calls: [] as string[] };
  const events = Array.from({ length: 60 }, (_, i) => ({ id: 100 - i, at: new Date(Date.now() - i * 60_000).toISOString(), actor_type: "account", actor_id: "acc_1", action: i === 0 ? "hive.claim" : "session.login", target_type: i === 0 ? "hive" : undefined, target_id: i === 0 ? "hv_1" : undefined, details: i === 0 ? { name: "Home" } : {} }));
  vi.stubGlobal("fetch", (async (input: RequestInfo | URL, init?: RequestInit) => {
    const req = new Request(input, init);
    const u = new URL(req.url);
    const key = `${req.method} ${u.pathname}`;
    state.calls.push(`${key}${u.search}`);
    switch (key) {
      case "GET /v1/me": return json(200, { id: "acc_1", email: "anna@example.de", locale: "en", totp_enabled: false, created_at: "" });
      case "GET /v1/hives": return json(200, { hives: [{ id: "hv_1", name: "Home", status: "active", online: false, claimed_at: "" }], shared: [] });
      case "GET /v1/plans": return json(200, { plans: tiers });
      // A code raises the limits; the plan stays Free (docs/runbooks/accounts.md, Supporters).
      case "GET /v1/me/plan": return json(200, { plan: { id: "free", name: "Free" }, addons: [], promos: state.promos, entitlements: tiers[state.promos.length ? 1 : 0]!.entitlements });
      case "POST /v1/me/promo": {
        const b = (await req.json()) as { code: string };
        if (b.code !== "THANKS-1") return json(404, { error: { code: "promo_invalid", message: "" } });
        if (state.promos.includes(b.code)) return json(409, { error: { code: "promo_redeemed", message: "" } });
        state.promos.push(b.code);
        return json(200, { status: "redeemed", entitlements: tiers[1]!.entitlements });
      }
      case "GET /v1/me/activity": {
        const before = Number(u.searchParams.get("before") ?? Infinity);
        const page = events.filter((e) => e.id < before).slice(0, 50);
        return json(200, { events: page, next_before: page.length === 50 ? page[page.length - 1]!.id : undefined });
      }
      case "GET /v1/hives/hv_1/activity": return json(200, { events: events.slice(0, 1) });
      case "GET /v1/me/export": return new Response(JSON.stringify({ account: { id: "acc_1" } }), { status: 200, headers: { "Content-Type": "application/json", "Content-Disposition": "attachment" } });
      default: return json(404, { error: { code: "not_found", message: "" } });
    }
  }) as typeof fetch);
  return state;
}
function mount(path: string) {
  const router = makeRouter(createMemoryHistory({ initialEntries: [path] }));
  render(<App router={router} queryClient={new QueryClient({ defaultOptions: { queries: { retry: false } } })} />);
  return userEvent.setup();
}
/** Unmounts, lets requests still in flight reach the stubbed fetch, then removes the stubs (a late request hitting the real fetch would mark the cloud down for the next test). */
async function settle() {
  cleanup();
  await new Promise((r) => setTimeout(r, 30));
  vi.unstubAllGlobals();
  vi.unstubAllEnvs();
}

afterEach(settle);

describe("plan page", () => {
  it("without a support link shows the account's own limits and the code field, nothing about Supporter", async () => {
    vi.stubEnv("VITE_SUPPORT_URL", "");
    const state = stub();
    const user = mount("/plan");
    expect(await screen.findByTestId("current-plan")).toHaveTextContent("Free");
    const mine = (key: string) => within(screen.getByTestId("my-limits")).getByText((_, el) => el?.getAttribute("data-key") === key);
    expect(mine("hives.max")).toHaveTextContent(/^3$/);
    await user.type(screen.getByLabelText("Code"), "THANKS-1");
    await user.click(screen.getByRole("button", { name: "Redeem" }));
    await waitFor(() => expect(mine("hives.max")).toHaveTextContent(/^10$/));
    expect(state.promos).toEqual(["THANKS-1"]);
    expect(screen.queryByTestId("tiers")).toBeNull();
    expect(screen.queryByRole("link", { name: "Support Camhive" })).toBeNull();
    expect(document.body.textContent).toContain("Never limited");
    expect(document.body.textContent).not.toMatch(/supporter/i);
  });
  it("refuses a support link that is no https address", () => {
    for (const bad of ["javascript:alert(1)", "http://pay.example", "pay.example"]) expect(() => checkSupportUrl(bad)).toThrow(/VITE_SUPPORT_URL/);
    expect(checkSupportUrl("")).toBeUndefined();
    expect(checkSupportUrl(SUPPORT)).toBe(SUPPORT);
  });
  it("with a support link shows the limits of both plans and the link, and a supporter's code raises the account's", async () => {
    vi.stubEnv("VITE_SUPPORT_URL", SUPPORT);
    const state = stub();
    const user = mount("/plan");
    expect(await screen.findByTestId("current-plan")).toHaveTextContent("Free");
    const inside = (id: string) => (key: string, plan: string) => within(screen.getByTestId(id)).getByText((_, el) => el?.getAttribute("data-key") === key && el.getAttribute("data-plan") === plan);
    await screen.findByTestId("tiers");
    const cell = inside("tiers"), mine = (key: string) => inside("my-limits")(key, "mine");
    const table: Array<[string, string, string]> = [["hives.max", "3", "10"], ["shares.max", "5", "15"], ["sessions.concurrent", "4", "10"], ["export.max_minutes", "60", "unlimited"], ["notify.devices", "5", "20"]];
    for (const [key, free, supporter] of table) {
      expect(cell(key, "free")).toHaveTextContent(new RegExp(`^${free}$`));
      expect(cell(key, "supporter")).toHaveTextContent(new RegExp(`^${supporter}$`));
      expect(mine(key)).toHaveTextContent(new RegExp(`^${free}$`));
    }
    // Only what the cloud limits today: no row for what is not built or is the same for everyone.
    expect(within(screen.getByTestId("tiers")).getAllByRole("term")).toHaveLength(2 * table.length);
    expect(screen.getByRole("link", { name: "Support Camhive" })).toHaveAttribute("href", SUPPORT);
    // Payment is outside Camhive: the page behind the link names the price, not the app.
    expect(document.body.textContent).not.toMatch(/€|upgrade|\bPlus\b|\bPro\b/i);

    await user.type(screen.getByLabelText("Code"), "NOPE");
    await user.click(screen.getByRole("button", { name: "Redeem" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("This promo code is not valid.");
    await user.clear(screen.getByLabelText("Code"));
    await user.type(screen.getByLabelText("Code"), "THANKS-1");
    await user.click(screen.getByRole("button", { name: "Redeem" }));
    expect(await screen.findByRole("status")).toHaveTextContent("Code redeemed.");
    await waitFor(() => expect(mine("hives.max")).toHaveTextContent("10"));
    expect(mine("export.max_minutes")).toHaveTextContent("unlimited");
    expect(screen.getByText("Promo codes used: THANKS-1")).toBeInTheDocument();
    expect(state.promos).toEqual(["THANKS-1"]);
  });
  it("formats limits", () => {
    const t = (k: string) => k;
    expect(formatLimit(-1, t)).toBe("plan.unlimited");
    expect(formatLimit(0, t)).toBe("0");
    expect(formatLimit(undefined, t)).toBe("—");
  });
});

describe("activity page", () => {
  it("lists events newest first with translated actions, pages by cursor, filters by hive, and downloads the export", async () => {
    const state = stub();
    const user = mount("/activity");
    const rows = await screen.findAllByTestId("event");
    expect(rows).toHaveLength(50);
    expect(rows[0]).toHaveTextContent("Hive claimed");
    expect(rows[0]).toHaveTextContent("hive hv_1");
    expect(rows[1]).toHaveTextContent("Signed in");
    await user.click(screen.getByRole("button", { name: "Load more" }));
    await waitFor(() => expect(screen.getAllByTestId("event")).toHaveLength(60));
    expect(state.calls.some((c) => c.startsWith("GET /v1/me/activity?before=51"))).toBe(true);
    expect(screen.queryByRole("button", { name: "Load more" })).toBeNull();

    await user.selectOptions(screen.getByLabelText("Show"), "hv_1");
    await waitFor(() => expect(screen.getAllByTestId("event")).toHaveLength(1));
    expect(state.calls.some((c) => c.startsWith("GET /v1/hives/hv_1/activity"))).toBe(true);

    vi.stubGlobal("URL", Object.assign(URL, { createObjectURL: () => "blob:x", revokeObjectURL: () => undefined }));
    const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => undefined);
    await user.click(screen.getByRole("button", { name: "Download my data (JSON)" }));
    await waitFor(() => expect(click).toHaveBeenCalled());
    expect(state.calls).toContain("GET /v1/me/export");
  });
});
