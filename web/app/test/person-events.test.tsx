import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createMemoryHistory } from "@tanstack/react-router";
import { QueryClient } from "@tanstack/react-query";
import { App } from "../src/App";
import { makeRouter } from "../src/router";
import { transport } from "../src/lib/transport";
import { resetCloudForTest } from "../src/lib/cloud";
import { dayStart, timelineMarks, withPersons, type ArchiveEvent } from "../src/lib/archive";
import { Timeline } from "../src/components/Timeline";
import { encryptionKey } from "../src/lib/archiveEncryption";
import { usePicture, type PictureAnswer } from "../src/lib/persons";
import i18n from "../src/i18n";

// #221, ADR-0025 decisions 4 and 5: persons in the event list and on the
// timeline of a camera, their pictures, and the detector's pause.
const DAY = "2026-11-09";
const day = dayStart(DAY);
const at = (h: number, m = 0, s = 0) => new Date(day.getTime() + ((h * 60 + m) * 60 + s) * 1000).toISOString();
const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
const jpeg = () => new Response(new Uint8Array([0xff, 0xd8, 0xff]), { status: 200, headers: { "Content-Type": "image/jpeg", "Cache-Control": "no-store" } });

const motion = (id: number, from: string, to?: string) => ({ id, kind: "motion", camera: "cam_1", at: from, end: to, data: { source: "camera" } });
const person = (id: number, episode: number, from: string, to?: string) => ({ id, kind: "object.person", camera: "cam_1", at: from, end: to, data: { episode, class: "person", confidence: 0.6123, box: [0.1, 0.1, 0.4, 0.9] } });
const EVENTS = [
  motion(1, at(8, 10), at(8, 15)), person(2, 1, at(8, 13), at(8, 15)),
  motion(3, at(9), at(9, 0, 12)),
  motion(4, at(10), at(10, 1)), person(5, 4, at(9, 59, 58), at(10, 1)), // the keyframe lay before the motion
];

type Opts = {
  capabilities?: string[]; role?: "owner" | "viewer"; events?: unknown[]; today?: unknown[];
  level?: string; encryption?: "off" | "locked" | "unlocked"; picture?: () => Response | Promise<Response>; onDelete?: () => void;
};

function stub(opts: Opts = {}) {
  const hive = { id: "hv_1", name: "Home", status: "active", online: true, claimed_at: "2026-11-09T00:00:00Z", version: "0.1.13",
    capabilities: opts.capabilities ?? ["analytics.objects", "archive.encryption", "motion"],
    lan: { host: "hv_1.h.camhive.app", port: 16017, addrs: ["192.168.1.20"], cert_issuer: "letsencrypt" }, relay_host: "hv_1.relay.camhive.app" };
  const state = { encryption: opts.encryption ?? "unlocked" };
  const pictures: Request[] = [];
  const asked: string[] = []; // paths on the hive
  vi.stubGlobal("fetch", (async (input: RequestInfo | URL, init?: RequestInit) => {
    const req = new Request(input, init);
    const u = new URL(req.url);
    if (u.pathname.endsWith("/thumbnail")) { // on the LAN and, when that fails, through the relay
      pictures.push(req);
      return (opts.picture ?? jpeg)();
    }
    if (u.host === "hv_1.h.camhive.app:16017") {
      asked.push(u.pathname);
      switch (`${req.method} ${u.pathname}`) {
        case "GET /healthz": return json(200, {});
        case "GET /v0/cameras": return json(200, [{ id: "cam_1", name: "Door", group: "", enabled: true, source: { kind: "rtsp", address: "" }, streams: { main: { Codec: "H264" } }, created_at: "", updated_at: "" }]);
        case "GET /v0/cameras/cam_1/archive/calendar": return json(200, [{ day: DAY }]);
        case "GET /v0/cameras/cam_1/archive/timeline": return json(200, [{ start: at(8), duration_ms: 3 * 3_600_000, bytes: 1, complete: true }]);
        case "GET /v0/cameras/cam_1/events": return json(200, u.searchParams.get("from") === day.toISOString() ? (opts.events ?? EVENTS) : (opts.today ?? []));
        case "GET /v0/cameras/cam_1/archive/play": return new Response(new Uint8Array([0, 0, 0, 1]), { status: 200, headers: { "Content-Type": "video/mp4" } });
        case "GET /v0/archive/encryption": return json(200, { sealing: state.encryption !== "off", state: state.encryption });
        case "POST /v0/archive/deletions": {
          if (!((await req.json()) as { dry_run: boolean }).dry_run) opts.onDelete?.();
          return json(200, { cameras: [{ camera: "cam_1", from: at(8), to: at(9), segments: 1, bytes: 1, pending: 0 }], exports: { count: 0, bytes: 0 } });
        }
        case "GET /v0/exports": return json(200, []);
        default: return json(404, { code: "not_found", message: "" });
      }
    }
    switch (`${req.method} ${u.pathname}`) {
      case "GET /v1/me": return json(200, { id: "acc_1", email: "anna@example.de", locale: "en", totp_enabled: false, created_at: "" });
      case "GET /v1/hives": return json(200, opts.role === "viewer" ? { hives: [], shared: [hive] } : { hives: [hive], shared: [] });
      case "GET /v1/me/plan": return json(200, { plan: { id: "free", name: "Free" }, addons: [], promos: [], entitlements: { "analytics.level": opts.level ?? "full" } });
      case "POST /v1/hives/hv_1/access": return json(201, { token: "tok_secret", session_id: "s_1", expires_at: new Date(Date.now() + 900_000).toISOString(), offline: false, role: opts.role ?? "owner", cameras: ["*"], hive, quality: "full", export_max_minutes: 10, ice_servers: [] });
      default: return json(404, { error: { code: "not_found", message: "" } });
    }
  }) as typeof fetch);
  return { pictures, asked, state };
}

/** Every blob URL made and given back, so a test sees what the page still holds. */
const blobs = { made: [] as string[], held: new Set<string>() };

function mount(path: string) {
  transport.invalidateAll();
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(<App router={makeRouter(createMemoryHistory({ initialEntries: [path] }))} queryClient={qc} />);
  return { qc, user: userEvent.setup() };
}

async function open() {
  blobs.made = [];
  blobs.held.clear();
  vi.stubGlobal("URL", Object.assign(URL, {
    createObjectURL: () => { const u = `blob:${blobs.made.length + 1}`; blobs.made.push(u); blobs.held.add(u); return u; },
    revokeObjectURL: (u: string) => void blobs.held.delete(u),
  }));
  const { qc, user } = mount(`/hives/hv_1?camera=cam_1&day=${DAY}`);
  const list = await screen.findByTestId("events", {}, { timeout: 5000 });
  await user.click(list.querySelector("summary")!);
  return { user, list, qc };
}

const rowsOf = (list: HTMLElement) => within(within(list).getByRole("list")).getAllByRole("listitem");

beforeEach(() => { resetCloudForTest(); localStorage.clear(); });
afterEach(async () => {
  cleanup();
  await new Promise((r) => setTimeout(r, 30)); // requests in flight still meet the stub
  vi.unstubAllGlobals();
  await i18n.changeLanguage("en");
});

describe("persons in the event list", () => {
  it("shows a person and the motion it belongs to as one row, and motion without a person as before", async () => {
    stub();
    const { list } = await open();
    expect(within(list).getByText("Events (3)")).toBeInTheDocument();
    const rows = rowsOf(list);
    expect(rows.map((r) => r.textContent)).toEqual([
      expect.stringMatching(/^09:59.*Person detected.*Motion from 10:00.*1 min.*seen by the camera/),
      expect.stringMatching(/^09:00.*Motion.*12 sec.*seen by the camera/),
      expect.stringMatching(/^08:13.*Person detected.*Motion from 08:10.*5 min.*seen by the camera/),
    ]);
    expect(within(rows[0]!).getByTestId("person-badge").querySelector("svg")).not.toBeNull(); // a shape, not only a colour
    expect(within(rows[1]!).queryByTestId("person-badge")).toBeNull();
    expect(list.textContent).not.toMatch(/0[.,]61|61\s?%/); // no fake precision
  });

  it("plays from the moment the person was seen", async () => {
    stub();
    const { list, user } = await open();
    await user.click(within(rowsOf(list)[2]!).getByRole("button"));
    await waitFor(() => expect(screen.getByTestId("position")).toHaveTextContent(new Date(at(8, 13)).toLocaleString()));
  });

  it("marks the person on the timeline inside its motion band", async () => {
    stub();
    await open();
    const marks = within(screen.getByTestId("timeline")).getAllByTestId("event");
    expect(marks.map((e) => e.dataset.kind)).toEqual(["motion", "object.person", "motion", "motion", "object.person"]);
    expect(marks[1]).toHaveAttribute("title", "08:13 Person detected");
    expect(marks[1]!.querySelector("svg")).not.toBeNull();
  });

  it("narrows the list to persons and says when there is none", async () => {
    stub();
    const { list, user } = await open();
    expect(within(list).getByRole("group", { name: "Show" })).toBeInTheDocument();
    const only = within(list).getByRole("button", { name: "Persons (2)" });
    expect(only).toHaveAttribute("aria-pressed", "false");
    await user.click(only);
    expect(only).toHaveAttribute("aria-pressed", "true");
    expect(rowsOf(list)).toHaveLength(2);
    await user.click(within(list).getByRole("button", { name: "All" }));
    expect(rowsOf(list)).toHaveLength(3);
  });

  it("says no person was detected, in both languages, never that nobody was there", async () => {
    stub({ events: [motion(3, at(9), at(9, 1))] });
    const { list, user } = await open();
    await user.click(within(list).getByRole("button", { name: "Persons (0)" }));
    expect(within(list).getByText("No person detected")).toBeInTheDocument();
    await act(async () => { await i18n.changeLanguage("de"); });
    expect(within(list).getByText("Keine Person erkannt")).toBeInTheDocument();
  });

  it("keeps a person whose motion Event is not in the answer", async () => {
    stub({ events: [person(2, 99, at(8, 13), at(8, 15))] });
    const { list } = await open();
    expect(rowsOf(list)[0]!.textContent).toMatch(/^08:13.*Person detected/);
    expect(rowsOf(list)[0]!.textContent).not.toMatch(/Motion/);
  });

  it.each([
    ["the hive does not declare analytics.objects", { capabilities: ["archive.encryption", "motion"] }],
    ["the owner's plan has motion only", { level: "motion" }],
  ])("has no badge, picture or filter when %s", async (_, opts) => {
    const { pictures } = stub(opts);
    const { list } = await open();
    await waitFor(() => expect(within(list).queryByTestId("person-badge")).toBeNull());
    expect(rowsOf(list)).toHaveLength(5); // the Events stand alone, as before
    expect(within(list).queryByRole("button", { name: /^Persons/ })).toBeNull();
    expect(within(list).queryByTestId("person-picture")).toBeNull();
    await waitFor(() => expect(blobs.held.size).toBe(0));
    if (!("level" in opts)) expect(pictures).toHaveLength(0);
  });
});

describe("the signs of persons on the timeline", () => {
  it("keep 18 px between them, and zooming in brings all back", async () => {
    vi.stubGlobal("ResizeObserver", class { // a bar 240 px wide: 18 px are 108 minutes of a day
      constructor(private cb: (e: Array<{ contentRect: { width: number } }>) => void) {}
      observe() { this.cb([{ contentRect: { width: 240 } }]); }
      disconnect() {}
    });
    const events = [person(1, 0, at(8)), person(2, 0, at(8, 20)), person(3, 0, at(9, 47)), person(4, 0, at(9, 48))] as ArchiveEvent[];
    render(<Timeline day={DAY} ranges={[]} events={withPersons(timelineMarks(events), events)} position={new Date(at(8, 20))} onSeek={() => undefined} />);
    const signs = () => screen.getAllByTestId("event").map((e) => e.title.slice(0, 5));
    expect(signs()).toEqual(["08:00", "09:48"]);
    await userEvent.setup().click(screen.getByRole("button", { name: "1h" }));
    expect(signs()).toEqual(["08:00", "08:20"]);
  });
});

describe("the picture of a person", () => {
  const one = { events: [motion(1, at(8, 10), at(8, 15)), person(2, 1, at(8, 13), at(8, 15))] };
  const picture = (list: HTMLElement) => within(list).getByTestId("person-picture");
  const inState = (list: HTMLElement, state: string) => waitFor(() => expect(picture(list)).toHaveAttribute("data-state", state));

  it("comes from the hive with the token in the header only, and is shown from a blob", async () => {
    const { pictures } = stub(one);
    const { list } = await open();
    const img = await within(list).findByRole("img", { name: "Picture of the person detected at 08:13" });
    expect(img).toHaveAttribute("src", blobs.made[0]);
    expect(pictures).toHaveLength(1);
    expect(pictures[0]!.url).toBe("https://hv_1.h.camhive.app:16017/v0/cameras/cam_1/events/2/thumbnail");
    expect(pictures[0]!.headers.get("Authorization")).toBe("Bearer tok_secret");
    expect(pictures[0]!.cache).toBe("no-store");
  });

  it("is in no cache of the app, and its blob goes with the page", async () => {
    stub(one);
    const { list, qc } = await open();
    await within(list).findByRole("img");
    const cached = qc.getQueryCache().getAll().map((q) => JSON.stringify([q.queryKey, q.state.data])).join();
    expect(cached).not.toMatch(/thumbnail|blob:/);
    expect(JSON.stringify([{ ...localStorage }, { ...sessionStorage }])).not.toMatch(/thumbnail|blob:/);
    cleanup();
    expect(blobs.held.size).toBe(0);
  });

  it("is fetched only on screen and released when it leaves", async () => {
    const seen: Array<(on: boolean) => void> = [];
    vi.stubGlobal("IntersectionObserver", class {
      constructor(cb: (e: Array<{ isIntersecting: boolean }>) => void) { seen.push((on) => cb([{ isIntersecting: on }])); }
      observe() {} disconnect() {}
    });
    const { pictures } = stub(one);
    const { list } = await open();
    await waitFor(() => expect(picture(list)).toBeInTheDocument());
    await new Promise((r) => setTimeout(r, 30));
    expect(pictures).toHaveLength(0);
    act(() => seen.forEach((f) => f(true)));
    await within(list).findByRole("img");
    act(() => seen.forEach((f) => f(false)));
    await waitFor(() => expect(within(list).queryByRole("img")).toBeNull());
    expect(blobs.held.size).toBe(0);
  });

  it("is asked for again when the Event may have a better one: a higher score, or its end", async () => {
    const e = person(2, 1, at(8, 13));
    const events: unknown[] = [motion(1, at(8, 10)), e];
    const { pictures } = stub({ events });
    const { list, qc } = await open();
    await within(list).findByRole("img");
    const update = async (next: unknown) => { events[1] = next; await act(() => qc.invalidateQueries({ queryKey: ["archive"] })); };
    await update({ ...e, data: { ...e.data, confidence: 0.9 } });
    await waitFor(() => expect(pictures).toHaveLength(2));
    await update({ ...e, data: { ...e.data, confidence: 0.9 }, end: at(8, 15) });
    await waitFor(() => expect(pictures).toHaveLength(3));
    await update(events[1]);
    await within(list).findByRole("img");
    expect(pictures).toHaveLength(3); // nothing new: the picture stays
    expect(blobs.held.size).toBe(1);
  });

  it("is not asked for while the archive is locked; the owner gets the way to unlock", async () => {
    const { pictures } = stub({ ...one, encryption: "locked" });
    const { list, user } = await open();
    await inState(list, "locked");
    expect(within(list).getByText("Person detected")).toBeInTheDocument();
    expect(within(list).getByText(/Pictures stay hidden while the recordings are locked/)).toBeInTheDocument();
    expect(pictures).toHaveLength(0);
    await user.click(within(list).getByRole("button", { name: "Unlock" }));
    expect(screen.getByTestId("archive-locked")).toContainElement(document.activeElement as HTMLElement);
  });

  it("offers a member no unlock", async () => {
    stub({ ...one, encryption: "locked", role: "viewer" });
    const { list } = await open();
    await inState(list, "locked");
    expect(within(list).getByText(/Pictures stay hidden/)).toBeInTheDocument();
    expect(within(list).queryByRole("button", { name: "Unlock" })).toBeNull();
  });

  it("goes at once when the archive gets locked, and comes back only from the hive", async () => {
    const { pictures } = stub(one);
    const { list, qc } = await open();
    await within(list).findByRole("img");
    act(() => { qc.setQueryData(encryptionKey("hv_1"), { sealing: true, state: "locked" }); });
    await inState(list, "locked");
    expect(within(list).queryByRole("img")).toBeNull();
    expect(blobs.held.size).toBe(0);
    act(() => { qc.setQueryData(encryptionKey("hv_1"), { sealing: true, state: "unlocked" }); });
    await within(list).findByRole("img");
    expect(pictures).toHaveLength(2);
  });

  it("answers a 423 that is newer than the state last read with the lock notice", async () => {
    const s = stub({ ...one, picture: () => { s.state.encryption = "locked"; return json(423, { code: "archive_locked", message: "" }); } });
    const { list } = await open();
    await inState(list, "locked");
    expect(await screen.findByTestId("archive-locked")).toBeInTheDocument();
  });

  it("goes with footage the owner deletes", async () => {
    let deleted = false;
    stub({ ...one, capabilities: ["analytics.objects", "archive.delete"], onDelete: () => { deleted = true; }, picture: () => (deleted ? json(404, { code: "no_thumbnail", message: "" }) : jpeg()) });
    const { list, user } = await open();
    await within(list).findByRole("img");
    await user.click(screen.getByRole("button", { name: "Delete this day…" }));
    await user.click(screen.getByRole("button", { name: "Preview" }));
    await user.click(await screen.findByRole("button", { name: "Delete permanently" }));
    await inState(list, "none");
    expect(blobs.held.size).toBe(0);
  });

  it("is quietly missing when the Event has none", async () => {
    stub({ ...one, picture: () => json(404, { code: "no_thumbnail", message: "" }) });
    const { list } = await open();
    await inState(list, "none");
    expect(within(list).queryByRole("img")).toBeNull();
    expect(within(list).queryByText(/picture/i)).toBeNull();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("says so when the hive does not answer", async () => {
    stub({ ...one, picture: () => Promise.reject(new TypeError("offline")) });
    const { list } = await open();
    await inState(list, "failed");
    expect(within(list).getByText("The picture could not be loaded.")).toBeInTheDocument();
    expect(within(list).getByText("Person detected")).toBeInTheDocument();
  });
});

describe("usePicture", () => {
  function Probe({ load, token }: { load: () => Promise<PictureAnswer>; token: string }) {
    return <p>{usePicture(load, true, "1", token).state}</p>;
  }
  const settled = (state: string) => waitFor(() => expect(screen.getByText(state)).toBeInTheDocument());

  it("tries again with a new token what failed, and leaves a shown picture alone", async () => {
    vi.stubGlobal("URL", Object.assign(URL, { createObjectURL: () => "blob:x", revokeObjectURL: () => undefined }));
    const load = vi.fn<() => Promise<PictureAnswer>>().mockResolvedValueOnce({ state: "failed" }).mockResolvedValue({ state: "ok", picture: new Blob(["x"]) });
    const { rerender } = render(<Probe load={load} token="expired" />);
    await settled("failed");
    rerender(<Probe load={load} token="fresh" />);
    await settled("shown");
    rerender(<Probe load={load} token="fresher" />);
    await settled("shown");
    expect(load).toHaveBeenCalledTimes(2);
  });
});

describe("a picture that arrives after its row has gone", () => {
  it("is cancelled and never becomes a blob", async () => {
    const createObjectURL = vi.fn(() => "blob:x");
    vi.stubGlobal("URL", Object.assign(URL, { createObjectURL, revokeObjectURL: () => undefined }));
    let answer: (a: PictureAnswer) => void = () => undefined;
    let signal: AbortSignal | undefined;
    function Probe() {
      return <p>{usePicture((s) => { signal = s; return new Promise((r) => { answer = r; }); }, true, "1", "tok").state}</p>;
    }
    const { unmount } = render(<Probe />);
    unmount();
    expect(signal!.aborted).toBe(true);
    await act(async () => answer({ state: "ok", picture: new Blob(["x"]) }));
    expect(createObjectURL).not.toHaveBeenCalled();
  });
});

const paused = (reason: string, end?: string) => ({ id: 90, kind: "analytics.degraded", camera: "", at: "2026-11-20T10:00:00Z", end, data: { reason } });
const REASONS = ["protocol_version", "unconfined", "start_failed", "crash", "timeout", "memory", "bad_answers", "user_refused", "files_changed", "directory_refused"];

describe("a paused detector on the camera page", () => {
  it.each(REASONS)("tells the owner about %s in a sentence of its own, also without the capability", async (reason) => {
    stub({ capabilities: ["motion"], today: [paused(reason)] });
    await open();
    const line = await screen.findByTestId("detection-paused");
    expect(line).toHaveTextContent(/Person detection has been paused since/);
    expect(line).toHaveTextContent(i18n.t(`detection.reason.${reason}`));
    for (const lng of ["en", "de"]) {
      const texts = REASONS.map((r) => i18n.t(`detection.reason.${r}`, { lng }));
      expect(new Set(texts).size).toBe(REASONS.length);
      expect(texts.join()).not.toMatch(/detection\.reason/);
    }
  });

  it("still speaks when a newer hive gives a reason the app does not know", async () => {
    stub({ today: [paused("overheated")] });
    await open();
    expect(await screen.findByTestId("detection-paused")).toHaveTextContent("The detector failed several times in a row.");
  });

  it("tells a member only that it is paused, not what the owner should do", async () => {
    stub({ role: "viewer", today: [paused("start_failed")] });
    await open();
    expect((await screen.findByTestId("detection-paused")).textContent).toMatch(/^Person detection has been paused since [^.]*\.$/);
  });

  it("is silent once the pause has ended", async () => {
    const today: unknown[] = [paused("crash")];
    stub({ today });
    const { qc } = await open();
    await screen.findByTestId("detection-paused");
    today[0] = paused("crash", "2026-11-20T11:00:00Z");
    await act(() => qc.invalidateQueries());
    await waitFor(() => expect(screen.queryByTestId("detection-paused")).toBeNull());
  });
});

describe("a paused detector on the hive page", () => {
  /** The hive page with no camera open, as a list, so no video starts; returns when the cameras are there. */
  async function openHive() {
    localStorage.setItem("camhive.live.layout", "list");
    const { qc } = mount("/hives/hv_1");
    await screen.findByTestId("camera", {}, { timeout: 5000 });
    return qc;
  }

  it("is told to the owner once, with the reason", async () => {
    stub({ today: [paused("start_failed")] });
    await openHive();
    expect(await screen.findByTestId("detection-paused")).toHaveTextContent(/Person detection has been paused since.*The detector did not start\. Restart the hive/);
    expect(screen.getAllByTestId("detection-paused")).toHaveLength(1);
  });

  it("is not doubled by the camera page", async () => {
    stub({ today: [paused("start_failed")] });
    await open();
    await screen.findByTestId("detection-paused");
    expect(screen.getAllByTestId("detection-paused")).toHaveLength(1);
  });

  it("is not told to a member, who cannot act on it", async () => {
    const { asked } = stub({ role: "viewer", today: [paused("start_failed")] });
    const qc = await openHive();
    await waitFor(() => expect(qc.isFetching()).toBe(0));
    expect(screen.queryByTestId("detection-paused")).toBeNull();
    expect(asked.filter((p) => p.endsWith("/events"))).toEqual([]);
  });
});
