import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createMemoryHistory } from "@tanstack/react-router";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { App } from "../src/App";
import { makeRouter } from "../src/router";
import { CameraAlerts } from "../src/components/CameraAlerts";
import type { Hive } from "../src/lib/hives";
import { cameraPrefs, KINDS, muteUntil, mutedFor, toSave, withCamera, withKind, type CameraNotify, type Mute, type NotifySettings, type Outage } from "../src/lib/notify";

const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });

const once = { email: true, push: true, repeat: "once" } as const;
const defaults: NotifySettings = {
  kinds: {
    "hive.offline": { email: true, push: true, repeat: "escalating" },
    "camera.offline": { email: true, push: true, repeat: "escalating" },
    "recording.stopped": { email: true, push: true, repeat: "escalating" },
    "storage.low": { email: true, push: true, repeat: "daily" },
    "disk.failing": once, "camera.degraded": once,
    motion: { email: false, push: true, repeat: "once" },
  },
  motion_mode: "immediate",
  time_zone: "UTC",
  quiet_hours: null,
  cameras: [],
  channels: ["email"],
};

/** A hive as the cloud lists it, by default one without person detection. */
const hive = (capabilities: string[] = ["motion"]) => ({ id: "hv_1", name: "Home", capabilities }) as unknown as Hive;

type Call = { key: string; body?: unknown };

/** A cloud that keeps one settings document, mutes and outages, and records every write. */
function stubCloud(start: NotifySettings = defaults, opts: { mutes?: Mute[]; outages?: Outage[]; calls?: Call[] } = {}) {
  let doc = structuredClone(start);
  const puts: NotifySettings[] = [];
  let mutes = [...(opts.mutes ?? [])];
  const outages = [...(opts.outages ?? [])];
  const calls = opts.calls ?? [];
  vi.stubGlobal("fetch", (async (input: RequestInfo | URL, init?: RequestInit) => {
    const req = new Request(input, init);
    const key = `${req.method} ${new URL(req.url).pathname}`;
    switch (key) {
      case "GET /v1/me": return json(200, { id: "acc_1", email: "anna@example.de", locale: "en", totp_enabled: false, created_at: "2026-11-09T00:00:00Z" });
      case "GET /v1/me/notifications": return json(200, doc);
      case "PUT /v1/me/notifications": {
        const body = (await req.json()) as NotifySettings;
        puts.push(body);
        doc = { ...body, channels: start.channels };
        return json(200, doc);
      }
      case "GET /v1/me/mutes": return json(200, { mutes });
      case "POST /v1/me/mutes": {
        const body = (await req.json()) as Mute;
        calls.push({ key, body });
        if (new Date(body.until).getTime() - Date.now() > 14 * 86_400_000) return json(400, { error: { code: "mute_too_long", message: "" } });
        const m = { ...body, id: `mu_${mutes.length + 1}`, created_at: new Date().toISOString() };
        mutes = [...mutes, m];
        return json(201, m);
      }
      case "GET /v1/me/outages": return json(200, { outages });
      case "GET /v1/hives": return json(200, { hives: [] });
      default: {
        const unmute = /^DELETE \/v1\/me\/mutes\/(.+)$/.exec(key);
        if (unmute) {
          calls.push({ key });
          mutes = mutes.filter((m) => m.id !== unmute[1]);
          return new Response(null, { status: 204 });
        }
        const outage = /^(GET|POST) \/v1\/me\/outages\/([^/]+)(\/ack)?$/.exec(key);
        const o = outage && outages.find((x) => x.id === outage[2]);
        if (o) {
          if (outage[3]) {
            calls.push({ key });
            o.acknowledged_at ??= "2026-12-21T10:00:00Z";
          }
          return json(200, o);
        }
        return json(404, { error: { code: "not_found", message: "" } });
      }
    }
  }) as typeof fetch);
  return puts;
}

afterEach(() => { cleanup(); vi.unstubAllGlobals(); });

describe("notification settings", () => {
  it("shows the plan's channels, saves switches and quiet hours", async () => {
    const puts = stubCloud();
    const router = makeRouter(createMemoryHistory({ initialEntries: ["/notifications"] }));
    render(<App router={router} queryClient={new QueryClient({ defaultOptions: { queries: { retry: false } } })} />);
    const user = userEvent.setup();

    const motionMail = await screen.findByRole("checkbox", { name: "Motion: e-mail" });
    expect(motionMail).not.toBeChecked();
    expect(screen.getByRole("checkbox", { name: "Camera offline: e-mail" })).toBeChecked();
    expect(screen.queryByRole("checkbox", { name: "Motion: push" })).toBeNull(); // push is not a channel here yet

    await user.click(motionMail);
    await user.click(screen.getByRole("checkbox", { name: "Quiet hours" }));
    await user.clear(screen.getByLabelText("From"));
    await user.type(screen.getByLabelText("From"), "22:00");
    await user.clear(screen.getByLabelText("Until"));
    await user.type(screen.getByLabelText("Until"), "07:00");
    await user.click(screen.getByRole("button", { name: "Save" }));

    expect(await screen.findByRole("status")).toHaveTextContent("Saved");
    expect(puts).toHaveLength(1);
    const [put] = puts as [NotifySettings];
    expect(put.kinds.motion).toEqual({ email: true, push: true, repeat: "once" });
    expect(Object.keys(put.kinds).sort()).toEqual([...KINDS].sort());
    expect(put.quiet_hours).toEqual({ start: "22:00", end: "07:00" });
    expect(put.time_zone).toBe(Intl.DateTimeFormat().resolvedOptions().timeZone); // every save carries the browser's zone
    expect(put.cameras).toEqual([]);
    expect("channels" in put).toBe(false);
  });

  it("chooses when each group notifies, shows the week's counts and keeps them out of the save (#157)", async () => {
    const puts = stubCloud({ ...defaults, counts: { episodes_week: 5600, pushes_week: 312 } });
    const router = makeRouter(createMemoryHistory({ initialEntries: ["/notifications"] }));
    render(<App router={router} queryClient={new QueryClient({ defaultOptions: { queries: { retry: false } } })} />);
    const user = userEvent.setup();

    expect(await screen.findByText("This week: 5,600 motion episodes, 312 push notifications.")).toBeInTheDocument();
    const motion = screen.getByRole("combobox", { name: "Motion: when" });
    expect(motion).toHaveDisplayValue("Each time");
    expect(screen.queryByRole("combobox", { name: "Storage low: when" })).toBeNull(); // outages and warnings always come at once
    expect(screen.getByText(/stays silent until it has been quiet/)).toBeInTheDocument();
    await user.selectOptions(motion, "Hourly summary");
    await user.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => expect(puts).toHaveLength(1));
    const [put] = puts as [NotifySettings];
    expect(put.motion_mode).toBe("hourly");
    expect(put.kinds["storage.low"]).toEqual(defaults.kinds["storage.low"]);
    expect("counts" in put).toBe(false);
  });

  it("sets each kind's channels and, for outages only, how often they remind (#175)", async () => {
    const puts = stubCloud();
    const router = makeRouter(createMemoryHistory({ initialEntries: ["/notifications"] }));
    render(<App router={router} queryClient={new QueryClient({ defaultOptions: { queries: { retry: false } } })} />);
    const user = userEvent.setup();

    const recording = await screen.findByRole("combobox", { name: "Recording stopped: reminders" });
    expect(recording).toHaveDisplayValue("After 30 min, 1 h, then every 6 h");
    expect(screen.getByRole("combobox", { name: "Storage low: reminders" })).toHaveDisplayValue("Once a day"); // an outage since the hive sends its end
    expect(screen.queryByRole("combobox", { name: "Disk failing: reminders" })).toBeNull();
    await user.selectOptions(screen.getByRole("combobox", { name: "Hive offline: reminders" }), "Every hour");
    await user.selectOptions(recording, "Never, tell me once");
    await user.click(screen.getByRole("checkbox", { name: "Disk failing: e-mail" }));
    await user.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => expect(puts).toHaveLength(1));
    const [put] = puts as [NotifySettings];
    expect(put.kinds["hive.offline"]).toEqual({ email: true, push: true, repeat: "1h" });
    expect(put.kinds["recording.stopped"]).toEqual({ email: true, push: true, repeat: "once" });
    expect(put.kinds["disk.failing"]).toEqual({ email: false, push: true, repeat: "once" });
    expect(put.kinds["storage.low"]).toEqual({ email: true, push: true, repeat: "daily" });
  });

  it("mutes for a period with a scope, shows the mute everywhere and ends it early (#175)", async () => {
    const calls: Call[] = [];
    stubCloud(defaults, { calls });
    const router = makeRouter(createMemoryHistory({ initialEntries: ["/notifications"] }));
    render(<App router={router} queryClient={new QueryClient({ defaultOptions: { queries: { retry: false } } })} />);
    const user = userEvent.setup();

    const length = await screen.findByRole("combobox", { name: "Mute for" });
    await user.selectOptions(length, "8 hours");
    await user.selectOptions(screen.getByRole("combobox", { name: "What to mute" }), "Motion");
    const before = Date.now();
    await user.click(screen.getByRole("button", { name: "Mute" }));

    await waitFor(() => expect(calls.filter((c) => c.key === "POST /v1/me/mutes")).toHaveLength(1));
    const body = calls[0]!.body as { until: string; kind?: string; hive_id?: string };
    expect(body.kind).toBe("motion");
    expect(body.hive_id).toBeUndefined();
    expect(new Date(body.until).getTime() - before).toBeGreaterThanOrEqual(8 * 3_600_000 - 1000);
    expect(new Date(body.until).getTime() - before).toBeLessThanOrEqual(8 * 3_600_000 + 60_000);

    // The banner on every page says what is muted until when, with a way to end it.
    const banner = await screen.findByTestId("mute-banner");
    expect(banner).toHaveTextContent(/Notifications muted until .+: motion/);
    await user.click(within(banner).getByRole("button", { name: "Unmute now" }));
    await waitFor(() => expect(calls.map((c) => c.key)).toContain("DELETE /v1/me/mutes/mu_1"));
    await waitFor(() => expect(screen.queryByTestId("mute-banner")).toBeNull());
  });

  it("opens an acknowledge link, stops the reminders and says the recovery still comes (#175)", async () => {
    const calls: Call[] = [];
    const outage: Outage = { id: "ot_1", kind: "camera.offline", hive_id: "hv_1", hive_name: "Home", camera_id: "cam_1", camera_name: "Garage", started_at: "2026-12-21T08:00:00Z", reminders: 2 };
    stubCloud(defaults, { outages: [outage], calls });
    const router = makeRouter(createMemoryHistory({ initialEntries: ["/outages/ot_1?ack=1"] }));
    render(<App router={router} queryClient={new QueryClient({ defaultOptions: { queries: { retry: false } } })} />);

    expect(await screen.findByText(/Reminders for this outage are stopped/)).toBeInTheDocument();
    expect(screen.getByText(/Garage is offline/)).toBeInTheDocument();
    expect(calls.map((c) => c.key)).toEqual(["POST /v1/me/outages/ot_1/ack"]);
    expect(screen.queryByRole("button", { name: "I know" })).toBeNull();
  });

  it("asks before acknowledging when the link has no ack, and lists open outages on demand", async () => {
    const calls: Call[] = [];
    const outage: Outage = { id: "ot_2", kind: "recording.stopped", hive_id: "hv_1", hive_name: "Home", camera_id: "", camera_name: "", started_at: "2026-12-21T08:00:00Z", reminders: 0 };
    stubCloud(defaults, { outages: [outage], calls });
    const router = makeRouter(createMemoryHistory({ initialEntries: ["/outages/ot_2"] }));
    render(<App router={router} queryClient={new QueryClient({ defaultOptions: { queries: { retry: false } } })} />);
    const user = userEvent.setup();

    const button = await screen.findByRole("button", { name: "I know" });
    expect(calls).toEqual([]);
    await user.click(button);
    expect(await screen.findByText(/Reminders for this outage are stopped/)).toBeInTheDocument();
    expect(calls.map((c) => c.key)).toEqual(["POST /v1/me/outages/ot_2/ack"]);
  });

  it("names a storage low outage by its hive", async () => {
    const outage: Outage = { id: "ot_3", kind: "storage.low", hive_id: "hv_1", hive_name: "Home", camera_id: "", camera_name: "", started_at: "2026-12-21T08:00:00Z", reminders: 1 };
    stubCloud(defaults, { outages: [outage] });
    const router = makeRouter(createMemoryHistory({ initialEntries: ["/outages/ot_3"] }));
    render(<App router={router} queryClient={new QueryClient({ defaultOptions: { queries: { retry: false } } })} />);
    expect(await screen.findByText(/Home is low on storage/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "I know" })).toBeInTheDocument();
  });

  it("switches motion notifications for one camera and keeps the rest", async () => {
    const other = { hive_id: "hv_1", camera_id: "cam_2", motion: false, cooldown_minutes: 30 };
    const puts = stubCloud({ ...defaults, cameras: [other] });
    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <CameraAlerts hive={hive()} cameraId="cam_1" />
      </QueryClientProvider>,
    );
    const user = userEvent.setup();
    const toggle = await screen.findByRole("checkbox", { name: "Motion notifications for this camera" });
    expect(toggle).toBeChecked();
    await user.selectOptions(screen.getByLabelText("After a push, silent until quiet for"), "30");
    await waitFor(() => expect(puts).toHaveLength(1));
    await user.click(toggle);
    await waitFor(() => expect(puts).toHaveLength(2));
    expect(puts[1]?.time_zone).toBe(Intl.DateTimeFormat().resolvedOptions().timeZone);
    expect(puts[1]?.cameras).toEqual([other, { hive_id: "hv_1", camera_id: "cam_1", motion: false, cooldown_minutes: 30 }]);
  });
});

describe("every motion or persons only (#226)", () => {
  const cam = (over: Partial<CameraNotify> = {}): CameraNotify => ({ hive_id: "hv_1", camera_id: "cam_1", motion: true, cooldown_minutes: 5, ...over });
  const show = async (capabilities: string[], ...cameras: CameraNotify[]) => {
    const puts = stubCloud({ ...defaults, cameras });
    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <CameraAlerts hive={hive(capabilities)} cameraId="cam_1" />
      </QueryClientProvider>,
    );
    await screen.findByRole("checkbox", { name: "Motion notifications for this camera" });
    return { puts, user: userEvent.setup() };
  };
  const choice = () => screen.queryByRole("combobox", { name: "Notify about" });

  it("offers the choice for a hive that detects persons, starts at every motion and says what persons only does", async () => {
    const { puts, user } = await show(["motion", "analytics.objects"], cam());
    expect(choice()).toHaveDisplayValue("Every motion");
    expect(within(choice()!).getAllByRole("option").map((o) => o.textContent)).toEqual(["Every motion", "Persons only"]);
    expect(screen.queryByText(/could not check/)).toBeNull();
    expect(choice()).not.toHaveAttribute("aria-describedby");
    await user.selectOptions(choice()!, "Persons only");
    await waitFor(() => expect(puts[0]?.cameras).toEqual([cam({ persons_only: true })]));
    expect(await screen.findByText(/could not check/)).toBeInTheDocument();
    expect(choice()).toHaveDisplayValue("Persons only");
    expect(choice()).toHaveAccessibleDescription(/could not check/);
  });

  it("does not offer it for a hive that cannot detect persons", async () => {
    await show(["motion"], cam());
    expect(choice()).toBeNull();
  });

  it("keeps a stored choice in sight when the hive no longer detects persons, says what happens and lets it go", async () => {
    const { puts, user } = await show(["motion"], cam({ persons_only: true }));
    expect(choice()).toHaveDisplayValue("Persons only");
    expect(screen.getByText("This hive cannot detect persons right now, so every motion notifies.")).toBeInTheDocument();
    expect(choice()).toHaveAccessibleDescription("This hive cannot detect persons right now, so every motion notifies.");
    await user.selectOptions(choice()!, "Every motion");
    await waitFor(() => expect(puts[0]?.cameras).toEqual([cam({ persons_only: false })]));
    await waitFor(() => expect(choice()).toBeNull());
  });

  it("is off with the camera's motion, and other changes keep it", async () => {
    const { puts, user } = await show(["analytics.objects"], cam({ persons_only: true }));
    await user.click(screen.getByRole("checkbox", { name: "Motion notifications for this camera" }));
    await waitFor(() => expect(puts[0]?.cameras).toEqual([cam({ motion: false, persons_only: true })]));
    await waitFor(() => expect(choice()).toBeDisabled());
  });
});

describe("mutes and kinds", () => {
  it("ends a mute after one or eight hours, or tomorrow at 08:00 local time", () => {
    const now = new Date(2026, 11, 21, 23, 30);
    expect(muteUntil("1h", now)).toEqual(new Date(2026, 11, 22, 0, 30));
    expect(muteUntil("8h", now)).toEqual(new Date(2026, 11, 22, 7, 30));
    expect(muteUntil("tomorrow", now)).toEqual(new Date(2026, 11, 22, 8, 0));
    expect(muteUntil("custom", now, "2026-12-24T18:00")).toEqual(new Date(2026, 11, 24, 18, 0));
  });

  it("finds the mutes that hold a hive or one of its cameras", () => {
    const all: Mute = { id: "mu_1", until: "x", created_at: "x" };
    const hive: Mute = { id: "mu_2", hive_id: "hv_1", until: "x", created_at: "x" };
    const camera: Mute = { id: "mu_3", hive_id: "hv_1", camera_id: "cam_1", until: "x", created_at: "x" };
    const other: Mute = { id: "mu_4", hive_id: "hv_2", until: "x", created_at: "x" };
    expect(mutedFor([all, hive, camera, other], "hv_1").map((m) => m.id)).toEqual(["mu_1", "mu_2"]);
    expect(mutedFor([all, hive, camera, other], "hv_1", "cam_1").map((m) => m.id)).toEqual(["mu_1", "mu_2", "mu_3"]);
  });

  it("saves kinds only: the deprecated events of old apps would override them", () => {
    const doc = { ...defaults, events: { offline: { email: false, push: false }, storage: { email: false, push: false }, motion: { email: false, push: false } } };
    const saved = toSave(doc);
    expect("events" in saved || "channels" in saved || "counts" in saved).toBe(false);
    expect(saved.kinds).toEqual(defaults.kinds);
  });

  it("changes one kind and keeps the others", () => {
    const next = withKind(defaults, "camera.offline", { repeat: "6h" });
    expect(next.kinds["camera.offline"]).toEqual({ email: true, push: true, repeat: "6h" });
    expect(next.kinds["hive.offline"]).toBe(defaults.kinds["hive.offline"]);
    expect(defaults.kinds["camera.offline"].repeat).toBe("escalating");
  });
});

describe("camera preferences", () => {
  it("defaults to motion on every 10 minutes and replaces in place", () => {
    expect(cameraPrefs(defaults, "hv_1", "cam_1")).toEqual({ hive_id: "hv_1", camera_id: "cam_1", motion: true, cooldown_minutes: 10 });
    const once = withCamera(defaults, { hive_id: "hv_1", camera_id: "cam_1", motion: false, cooldown_minutes: 10 });
    const twice = withCamera(once, { hive_id: "hv_1", camera_id: "cam_1", motion: true, cooldown_minutes: 5 });
    expect(twice.cameras).toEqual([{ hive_id: "hv_1", camera_id: "cam_1", motion: true, cooldown_minutes: 5 }]);
    expect(defaults.cameras).toEqual([]);
  });
});
