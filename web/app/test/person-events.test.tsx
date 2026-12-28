import { useState } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createMemoryHistory } from "@tanstack/react-router";
import { QueryClient } from "@tanstack/react-query";
import { App } from "../src/App";
import { makeRouter } from "../src/router";
import { transport } from "../src/lib/transport";
import { resetCloudForTest } from "../src/lib/cloud";
import { dayStart, timelineMarks, withPersons, type ArchiveEvent } from "../src/lib/archive";
import { Timeline } from "../src/components/Timeline";
import { EventList } from "../src/components/EventList";
import type { PersonPictures } from "../src/components/PersonEvent";
import { encryptionKey } from "../src/lib/archiveEncryption";
import { usePicture, type PictureAnswer, type PictureShelf } from "../src/lib/persons";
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
  level?: string; noLan?: boolean; encryption?: "off" | "locked" | "unlocked"; picture?: () => Response | Promise<Response>; onDelete?: () => void;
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
      if (opts.noLan && u.host === "hv_1.h.camhive.app:16017") throw new TypeError("unreachable");
      return (opts.picture ?? jpeg)();
    }
    if (opts.noLan && u.host === "hv_1.h.camhive.app:16017") throw new TypeError("unreachable");
    if (u.host === "hv_1.h.camhive.app:16017" || (opts.noLan && u.host === "hv_1.relay.camhive.app")) {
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

/** The persons of the day, in sight without opening the list. */
const strip = () => screen.getByTestId("persons");
const tiles = () => within(within(strip()).getByRole("toolbar")).getAllByRole("button");
const tileAt = (time: string) => within(strip()).getByRole("button", { name: `Person detected at ${time}` });
const signAt = (time: string) => within(screen.getByTestId("timeline")).getByRole("button", { name: `Person detected at ${time}, on the timeline` });
const position = (h: number, m: number, s = 0) => waitFor(() => expect(screen.getByTestId("position")).toHaveTextContent(new Date(at(h, m, s)).toLocaleString()));
/** An IntersectionObserver the test speaks for; returns how to say it to the element. */
function observed() {
  const seen = new Map<Element, (on: boolean) => void>();
  vi.stubGlobal("IntersectionObserver", class {
    constructor(private cb: (e: Array<{ isIntersecting: boolean }>) => void) {}
    observe(el: Element) { seen.set(el, (on) => this.cb([{ isIntersecting: on }])); }
    disconnect() {}
  });
  return (within_: Element, on: boolean) => act(() => { for (const [el, tell] of seen) if (within_.contains(el)) tell(on); });
}

type User = ReturnType<typeof userEvent.setup>;
const noPictures: PersonPictures = { load: async () => ({ state: "none" }), shelf: new Map(), token: "", epoch: 0, locked: false };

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
      expect.stringMatching(/^09:59.*Person detected.*Motion from 10:00.*1 min$/),
      expect.stringMatching(/^09:00.*Motion.*12 sec$/),
      expect.stringMatching(/^08:13.*Person detected.*Motion from 08:10.*5 min$/),
    ]);
    expect(within(rows[0]!).getByTestId("person-badge").querySelector("svg")).not.toBeNull(); // a shape, not only a colour
    expect(within(rows[1]!).queryByTestId("person-badge")).toBeNull();
    expect(list.textContent).not.toMatch(/0[.,]61|61\s?%/); // no fake precision
  });

  it("plays from five seconds before the person was first seen", async () => {
    stub();
    const { list, user } = await open();
    await user.click(within(rowsOf(list)[2]!).getByRole("button"));
    await position(8, 12, 55);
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

describe("the persons of the day", () => {
  it("are in sight without opening the list, newest first, each with its picture and time", async () => {
    stub();
    mount(`/hives/hv_1?camera=cam_1&day=${DAY}`);
    await screen.findByTestId("persons", {}, { timeout: 5000 });
    expect(within(strip()).getByRole("heading", { name: "Persons (2)" })).toBeInTheDocument();
    expect(tiles().map((b) => b.textContent)).toEqual(["09:59", "08:13"]);
    expect(await within(strip()).findAllByRole("img")).toHaveLength(2);
  });

  it("stand right under the timeline, above the days", async () => {
    stub();
    await open();
    const follows = (a: HTMLElement, b: HTMLElement) => !!(a.compareDocumentPosition(b) & Node.DOCUMENT_POSITION_FOLLOWING);
    expect(follows(screen.getByTestId("timeline"), strip())).toBe(true);
    expect(follows(strip(), await screen.findByTestId("calendar"))).toBe(true);
  });

  it("do not decide where the page stands: it goes to the timeline once per opened camera, and the days scroll only sideways", async () => {
    const scrolled: Element[] = [];
    Object.assign(Element.prototype, { scrollIntoView(this: Element) { scrolled.push(this); } });
    try {
      stub();
      const { user, qc } = await open();
      const calendar = await screen.findByTestId("calendar");
      await waitFor(() => expect(scrolled).toHaveLength(1));
      expect(scrolled[0]).toContainElement(screen.getByTestId("timeline"));
      expect(scrolled[0]).not.toContainElement(strip());
      vi.spyOn(calendar, "clientWidth", "get").mockReturnValue(100);
      const today = within(calendar).getAllByRole("button").at(-1)!;
      vi.spyOn(today, "offsetLeft", "get").mockReturnValue(500);
      vi.spyOn(today, "offsetWidth", "get").mockReturnValue(40);
      await user.click(today);
      await waitFor(() => expect(calendar.scrollLeft).toBe(470));
      await act(() => qc.refetchQueries({ queryKey: ["archive"] }));
      await user.selectOptions(screen.getByLabelText("Stream"), "sub"); // a calendar of its own
      await waitFor(() => expect(qc.getQueryData(["archive", "cam_1", "sub", "calendar"])).toBeDefined());
      await screen.findByTestId("calendar");
      expect(scrolled).toHaveLength(1);
    } finally {
      delete (Element.prototype as Partial<Element>).scrollIntoView;
    }
  });

  it.each([["a click", async (u: User, b: HTMLElement) => u.click(b)], ["Enter", async (u: User, b: HTMLElement) => { b.focus(); await u.keyboard("{Enter}"); }], ["Space", async (u: User, b: HTMLElement) => { b.focus(); await u.keyboard(" "); }]])("play from just before the first sighting on %s, and the one picked is marked", async (_, press) => {
    stub();
    const { user } = await open();
    await press(user, tileAt("08:13"));
    await position(8, 12, 55);
    expect(tiles().map((b) => b.getAttribute("aria-current"))).toEqual([null, "true"]);
    await user.click(screen.getByRole("button", { name: "Back to live" }));
    await waitFor(() => expect(screen.queryByTestId("position")).toBeNull());
  });

  it("marks none as played once the page is back to live", async () => {
    stub({ today: [person(2, 0, new Date().toISOString(), new Date().toISOString())] });
    const { user } = mount("/hives/hv_1?camera=cam_1");
    await screen.findByTestId("persons", {}, { timeout: 5000 });
    await user.click(tiles()[0]!);
    expect(tiles()[0]).toHaveAttribute("aria-current", "true");
    await user.click(screen.getByRole("button", { name: "Back to live" }));
    await waitFor(() => expect(tiles()[0]).not.toHaveAttribute("aria-current"));
  });

  it("begin with the recording when it starts less than five seconds before the sighting", async () => {
    stub({ events: [person(2, 0, at(8, 0, 2), at(8, 1))] }); // the footage begins at 8:00:00
    const { user } = await open();
    await user.click(tileAt("08:00"));
    await position(8, 0);
  });

  it("are one stop for the Tab key; the arrows, Home and End reach every one of a hundred and twenty", async () => {
    stub({ events: Array.from({ length: 120 }, (_, i) => person(i + 1, 0, at(8, i), at(8, i, 5))) });
    const { user } = await open();
    expect(tiles()).toHaveLength(120);
    const stops = () => tiles().filter((b) => b.tabIndex === 0);
    expect(stops()).toEqual([tiles()[0]]);
    act(() => tiles()[0]!.focus());
    await user.keyboard("{ArrowRight}{ArrowRight}{ArrowLeft}");
    expect(tiles()[1]).toHaveFocus();
    expect(stops()).toEqual([tiles()[1]]);
    await user.keyboard("{End}");
    expect(tiles()[119]).toHaveFocus();
    await user.keyboard("{ArrowRight}{Home}{ArrowLeft}");
    expect(tiles()[0]).toHaveFocus();
    expect(fireEvent.keyDown(tiles()[0]!, { key: "End" })).toBe(false); // or the page would jump to its end as well
  }, 20_000);

  it("ask for the pictures on screen only, not for a hundred at once", async () => {
    const show = observed();
    const { pictures } = stub({ events: Array.from({ length: 120 }, (_, i) => person(i + 1, 0, at(8, i), at(8, i, 5))) });
    await open();
    expect(tiles()).toHaveLength(120);
    tiles().slice(0, 7).forEach((b) => show(b, true));
    await waitFor(() => expect(within(strip()).getAllByRole("img")).toHaveLength(7));
    expect(pictures).toHaveLength(7);
  }, 20_000);

  it("are not there on a day without any, and the list says that none was detected", async () => {
    stub({ events: [motion(3, at(9), at(9, 1))] });
    const { list, user } = await open();
    expect(screen.queryByTestId("persons")).toBeNull();
    await user.click(within(list).getByRole("button", { name: "Persons (0)" }));
    expect(within(list).getByText("No person detected")).toBeInTheDocument();
  });

  it("keep the sign without a picture, and it plays all the same", async () => {
    stub({ picture: () => json(404, { code: "no_thumbnail", message: "" }) });
    const { user } = await open();
    await waitFor(() => expect(within(tileAt("08:13")).getByTestId("person-picture")).toHaveAttribute("data-state", "none"));
    expect(tileAt("08:13").querySelector("svg")).not.toBeNull();
    await user.click(tileAt("08:13"));
    await position(8, 12, 55);
  });

  it("are looked at without playing anything, which would hold off the automatic lock (ADR-0019)", async () => {
    const { asked } = stub();
    const { user } = await open();
    await within(strip()).findAllByRole("img");
    await user.hover(signAt("08:13"));
    expect(asked.filter((p) => /archive\/(play|audio)/.test(p))).toEqual([]);
  });

  it("come through the relay when the hive is not on this network", async () => {
    const { pictures } = stub({ noLan: true });
    await open();
    await within(strip()).findAllByRole("img");
    expect(pictures.map((r) => new URL(r.url).host)).toEqual(["hv_1.relay.camhive.app", "hv_1.relay.camhive.app"]);
    expect(pictures[0]!.headers.get("Authorization")).toBe("Bearer tok_secret");
  });

  it("are named in German too", async () => {
    stub();
    await open();
    await act(async () => { await i18n.changeLanguage("de"); });
    expect(within(strip()).getByRole("heading", { name: "Personen (2)" })).toBeInTheDocument();
    expect(tiles()[1]).toHaveAccessibleName("Person erkannt um 08:13");
    expect(within(screen.getByTestId("timeline")).getByRole("toolbar")).toHaveAccessibleName("Personen auf der Zeitleiste");
    expect(within(screen.getByTestId("timeline")).getByRole("button", { name: "Person erkannt um 08:13, auf der Zeitleiste" })).toBeInTheDocument();
  });
});

describe("a person's sign on the timeline", () => {
  const peek = () => screen.queryByTestId("person-peek");

  it("stands on its motion's band, beside the slider and not inside it", async () => {
    stub();
    await open();
    const marks = within(screen.getByTestId("timeline")).getAllByTestId("event");
    expect(marks.map((e) => e.dataset.kind)).toEqual(["motion", "motion", "motion", "object.person", "object.person"]);
    expect(signAt("08:13").querySelector("svg")).not.toBeNull();
    expect(screen.getByRole("slider")).not.toContainElement(signAt("08:13"));
  });

  it("shows the picture under the mouse, from the one already here, and takes it away again", async () => {
    const { pictures } = stub();
    const { user } = await open();
    await within(strip()).findAllByRole("img");
    await user.hover(signAt("08:13"));
    expect(await within(peek()!).findByRole("img", { name: "Picture of the person detected at 08:13" })).toBeInTheDocument();
    expect(peek()).toHaveTextContent("08:13");
    expect(pictures).toHaveLength(2);
    await user.unhover(signAt("08:13"));
    expect(peek()).toBeNull();
  });

  it("takes the picture away when the page scrolls, by mouse and by keyboard", async () => {
    stub();
    const { user } = await open();
    const frame = () => act(() => new Promise<void>((r) => { requestAnimationFrame(() => r()); }));
    for (const show of [() => user.hover(signAt("08:13")), async () => act(() => signAt("09:59").focus())]) {
      await show();
      expect(peek()).not.toBeNull();
      fireEvent.scroll(window); // what bringing a focused sign into view makes
      expect(peek()).not.toBeNull();
      await frame();
      fireEvent.scroll(window);
      expect(peek()).toBeNull();
    }
  });

  it("shows the picture on keyboard focus, moves with the arrows, goes on Escape", async () => {
    stub();
    const { user } = await open();
    act(() => screen.getByRole("slider").focus());
    await user.tab();
    expect(signAt("08:13")).toHaveFocus();
    expect(peek()).toHaveTextContent("08:13");
    await user.keyboard("{ArrowRight}");
    expect(peek()).toHaveTextContent("09:59");
    await user.keyboard("{Escape}");
    expect(peek()).toBeNull();
    await user.keyboard("{Enter}");
    await position(9, 59, 53);
    act(() => signAt("08:13").focus());
    expect(peek()).toHaveTextContent("08:13");
    await user.tab();
    expect(peek()).toBeNull();
  });

  it("plays from the person on a click, not from the spot under the pointer, and marks the picture below", async () => {
    stub();
    const { user } = await open();
    await user.click(signAt("08:13"));
    await position(8, 12, 55);
    expect(tileAt("08:13")).toHaveAttribute("aria-current", "true");
    expect(tiles().map((b) => b.tabIndex)).toEqual([-1, 0]); // Tab leads to it
  });

  it("scrolls the strip, and only the strip, to a picture out of sight", async () => {
    stub();
    const { user } = await open();
    const box = within(strip()).getByRole("toolbar");
    vi.spyOn(box, "clientWidth", "get").mockReturnValue(300);
    vi.spyOn(tileAt("08:13"), "offsetLeft", "get").mockReturnValue(900);
    vi.spyOn(tileAt("08:13"), "offsetWidth", "get").mockReturnValue(100);
    await user.click(signAt("08:13"));
    await waitFor(() => expect(box.scrollLeft).toBe(800));
    vi.spyOn(tileAt("09:59"), "offsetWidth", "get").mockReturnValue(100);
    vi.spyOn(tileAt("09:59"), "offsetLeft", "get").mockReturnValue(700); // cut off to the left
    await user.click(signAt("09:59"));
    await waitFor(() => expect(box.scrollLeft).toBe(600));
    box.scrollLeft = 650;
    vi.spyOn(tileAt("08:13"), "offsetLeft", "get").mockReturnValue(850);
    await user.click(signAt("08:13"));
    await waitFor(() => expect(tileAt("08:13")).toHaveAttribute("aria-current", "true"));
    expect(box.scrollLeft).toBe(650); // whole in sight: it stays
  });

  it("plays at once on a tap: the strip has the picture, nothing covers the bar", async () => {
    stub();
    await open();
    const sign = signAt("08:13");
    fireEvent.pointerEnter(sign, { pointerType: "touch" });
    fireEvent.pointerDown(sign, { pointerId: 1, pointerType: "touch", clientX: 10 });
    fireEvent.pointerUp(sign, { pointerId: 1, pointerType: "touch", clientX: 10 });
    act(() => sign.focus()); // some browsers focus what was tapped
    expect(peek()).toBeNull();
    fireEvent.click(screen.getByRole("slider"), { clientX: 10 }); // the slider has captured the pointer, and gets the click
    await position(8, 12, 55);
  });

  it("can be where a drag begins", async () => {
    stub();
    const { user } = await open();
    const bar = screen.getByTestId("timeline");
    vi.spyOn(bar, "getBoundingClientRect").mockReturnValue({ left: 0, width: 240, top: 0, height: 80, right: 240, bottom: 80, x: 0, y: 0, toJSON: () => ({}) });
    fireEvent.click(bar, { clientX: 85 });
    await position(8, 30);
    const sign = signAt("08:13");
    fireEvent.pointerDown(sign, { pointerId: 1, button: 0, pointerType: "mouse", clientX: 82 });
    fireEvent.pointerMove(bar, { pointerId: 1, pointerType: "mouse", clientX: 92 });
    fireEvent.pointerUp(bar, { pointerId: 1, pointerType: "mouse", clientX: 92 });
    fireEvent.click(bar, { clientX: 92 });
    await position(9, 30);
    // A finger's drag ends without a click; the next key press is on its own sign.
    fireEvent.pointerDown(sign, { pointerId: 2, pointerType: "touch", clientX: 82 });
    fireEvent.pointerMove(bar, { pointerId: 2, pointerType: "touch", clientX: 92 });
    fireEvent.pointerUp(bar, { pointerId: 2, pointerType: "touch", clientX: 92 });
    act(() => signAt("09:59").focus());
    await user.keyboard("{Enter}");
    await position(9, 59, 53);
  });
});

describe("motion without a person", () => {
  const burst = [motion(1, at(8, 10), at(8, 10, 2)), motion(2, at(8, 20), at(8, 20, 3)), motion(3, at(8, 40), at(8, 40, 13)), motion(4, at(9, 5), at(9, 5, 4))];

  it("is one row an hour with number and total length, and opens to the single events, each of which plays", async () => {
    stub({ events: burst });
    const { list, user } = await open();
    expect(within(list).getByText("Events (4)")).toBeInTheDocument();
    expect(rowsOf(list).map((r) => r.textContent)).toEqual([expect.stringMatching(/^09:05.*Motion.*4 sec/), expect.stringMatching(/^08:00 – 09:00.*3 motions.*18 sec in total/)]);
    const hour = within(list).getByRole("button", { name: /3 motions/ });
    expect(hour).toHaveAttribute("aria-expanded", "false");
    await user.click(hour);
    expect(hour).toHaveAttribute("aria-expanded", "true");
    const single = within(hour.closest("li")!).getAllByRole("listitem");
    expect(single.map((r) => r.textContent!.slice(0, 5))).toEqual(["08:40", "08:20", "08:10"]);
    await user.click(within(single[1]!).getByRole("button"));
    await position(8, 20);
    await user.click(hour);
    expect(within(hour.closest("li")!).queryAllByRole("listitem")).toHaveLength(0);
  });

  it("stays open while the list is read again", async () => {
    const events: unknown[] = [...burst];
    stub({ events });
    const { list, user, qc } = await open();
    await user.click(within(list).getByRole("button", { name: /3 motions/ }));
    events.push(motion(5, at(8, 50), at(8, 50, 2)));
    await act(() => qc.invalidateQueries({ queryKey: ["archive"] }));
    expect(await within(list).findByRole("button", { name: /4 motions/ })).toHaveAttribute("aria-expanded", "true");
  });

  it("ends its last hour at 24:00", async () => {
    stub({ events: [motion(1, at(23, 10), at(23, 11)), motion(2, at(23, 20), at(23, 21))] });
    const { list } = await open();
    expect(rowsOf(list)[0]!.textContent).toMatch(/^23:00 – 24:00/);
  });

  it("says once where all motion was seen, and in each row where that differs", async () => {
    const events: unknown[] = [...burst];
    stub({ events });
    const { list, qc, user } = await open();
    expect(within(list).getAllByText(/seen by the camera/)).toHaveLength(1);
    expect(within(list).getByText("All motion this day was seen by the camera.")).toBeInTheDocument();
    events[0] = { ...burst[0]!, data: { source: "frames" } };
    await act(() => qc.invalidateQueries({ queryKey: ["archive"] }));
    await waitFor(() => expect(within(list).queryByText(/All motion this day/)).toBeNull());
    expect(rowsOf(list)[0]!.textContent).toMatch(/seen by the camera/);
    expect(list.querySelector("p")).toBeNull();
    expect(rowsOf(list)[1]!.textContent).not.toMatch(/seen/); // of both kinds: the single events tell
    await user.click(within(list).getByRole("button", { name: /3 motions/ }));
    expect(within(list).getAllByRole("listitem").at(-1)!.textContent).toMatch(/^08:10.*seen in the picture/);
  });
});

describe("the hours of the list where clocks change", () => {
  const zone = process.env.TZ;
  afterEach(() => { process.env.TZ = zone; if (zone === undefined) delete process.env.TZ; });
  const labels = async (lang: string, ...starts: number[]) => {
    process.env.TZ = "Europe/Berlin";
    await i18n.changeLanguage(lang);
    const events = starts.flatMap((s, i) => [5, 25].map((m, k) => motion(i * 2 + k + 1, new Date(s + m * 60_000).toISOString(), new Date(s + m * 60_000 + 2000).toISOString()))) as ArchiveEvent[];
    render(<EventList marks={timelineMarks(events)} onPick={() => undefined} />);
    return within(screen.getByTestId("events")).getAllByRole("button").map((b) => b.querySelector("span")!.textContent);
  };
  const autumn = [0, 1, 2, 3].map((h) => Date.UTC(2026, 9, 24, 23 + h)); // 01:00, 02:00 twice, 03:00
  const spring = [0, 1].map((h) => Date.UTC(2026, 2, 29, h)); // 01:00, then 03:00

  it.each([["en", "02:00 – 03:00 GMT+1", "02:00 – 03:00 GMT+2"], ["de", "02:00 – 03:00 MEZ", "02:00 – 03:00 MESZ"]])("tell the hour that comes twice in autumn apart (%s)", async (lang, second, first) => {
    expect(await labels(lang, ...autumn)).toEqual(["03:00 – 04:00", second, first, "01:00 – 02:00"]);
  });

  it.each(["en", "de"])("are an hour each on the day in spring that has none from 2 to 3 (%s)", async (lang) => {
    expect(await labels(lang, ...spring)).toEqual(["03:00 – 04:00", "01:00 – 02:00"]);
  });
});

describe("the focus in the list, when a row changes its shape", () => {
  const show = (events: unknown[], more = false) => {
    const all = events as ArchiveEvent[];
    return <><EventList marks={withPersons(timelineMarks(all), all)} onPick={() => undefined} />{more && <button>elsewhere</button>}</>;
  };
  const list = () => screen.getByTestId("events");
  const going = motion(3, at(8, 50));

  it("goes with a motion that ends into the row of its hour", () => {
    const before = [motion(1, at(8, 10), at(8, 11)), motion(2, at(8, 20), at(8, 21))];
    const { rerender } = render(show([...before, going]));
    act(() => within(list()).getByRole("button", { name: /ongoing/ }).focus());
    rerender(show([...before, going])); // read again, nothing new
    rerender(show([...before, { ...going, end: at(8, 51) }]));
    expect(within(list()).getByRole("button", { name: /3 motions/ })).toHaveFocus();
  });

  it("goes to the motion itself when its hour is open", async () => {
    const before = [motion(1, at(8, 10), at(8, 11)), motion(2, at(8, 20), at(8, 21))];
    const { rerender } = render(show([...before, going]));
    await userEvent.setup().click(within(list()).getByRole("button", { name: /2 motions/ }));
    act(() => within(list()).getByRole("button", { name: /ongoing/ }).focus());
    rerender(show([...before, { ...going, end: at(8, 51) }]));
    expect(within(list()).getByRole("button", { name: /08:50/ })).toHaveFocus();
  });

  it("goes with the only motion of an hour when that gets a neighbour", () => {
    const { rerender } = render(show([motion(1, at(8, 10), at(8, 11)), motion(9, at(6), at(6, 1))]));
    act(() => within(list()).getByRole("button", { name: /08:10/ }).focus());
    rerender(show([motion(1, at(8, 10), at(8, 11)), motion(2, at(8, 20), at(8, 21)), motion(9, at(6), at(6, 1))]));
    expect(within(list()).getByRole("button", { name: /2 motions/ })).toHaveFocus();
  });

  it("goes to the person found in the motion", () => {
    const { rerender } = render(show([going]));
    act(() => within(list()).getByRole("button", { name: /ongoing/ }).focus());
    rerender(show([going, person(4, 3, at(8, 50, 4))]));
    expect(within(list()).getByRole("button", { name: /Person detected/ })).toHaveFocus();
  });

  it.each([[1, "Motion"], [2, "Person detected"]])("goes from an hour's row that is one no more to what it held (a person in motion %i)", (of, name) => {
    const both = [motion(1, at(8, 10), at(8, 11)), motion(2, at(8, 20), at(8, 21))];
    const { rerender } = render(show(both));
    act(() => within(list()).getByRole("button", { name: /2 motions/ }).focus());
    rerender(show([...both, person(4, of, at(8, of * 10, 4))]));
    expect(within(list()).getByRole("button", { name: new RegExp(name) })).toHaveFocus();
  });

  it("is not taken from where the reader has gone since", () => {
    const { rerender } = render(show([motion(1, at(8, 10), at(8, 11))], true));
    const row = within(list()).getByRole("button", { name: /08:10/ });
    const twice = [motion(1, at(8, 10), at(8, 11)), motion(2, at(8, 20), at(8, 21))];
    act(() => { row.focus(); screen.getByRole("button", { name: "elsewhere" }).focus(); });
    rerender(show(twice, true));
    expect(screen.getByRole("button", { name: "elsewhere" })).toHaveFocus();
    rerender(show(twice.slice(0, 1), true));
    act(() => { const again = within(list()).getByRole("button", { name: /08:10/ }); again.focus(); again.blur(); });
    rerender(show(twice, true));
    expect(document.body).toHaveFocus();
  });
});

describe("the signs of persons on the timeline", () => {
  it("keep 18 px between them, and zooming in brings all back", async () => {
    vi.stubGlobal("ResizeObserver", class { // a bar 240 px wide: 18 px are 108 minutes of a day
      constructor(private cb: (e: Array<{ contentRect: { width: number } }>) => void) {}
      observe() { this.cb([{ contentRect: { width: 240 } }]); }
      disconnect() {}
    });
    const events = [person(1, 0, at(8)), person(2, 0, at(8, 20)), person(3, 0, at(9, 47)), person(4, 0, at(9, 48)), person(5, 0, at(6, 10), at(8, 30))] as ArchiveEvent[];
    render(<Timeline day={DAY} ranges={[]} events={withPersons(timelineMarks(events), events).sort((a, b) => a.at - b.at)} position={new Date(at(8, 20))} onSeek={() => undefined} persons={{ pictures: noPictures, onPick: () => undefined }} />);
    const signs = () => screen.getAllByTestId("event").map((e) => /\d\d:\d\d/.exec(e.getAttribute("aria-label")!)![0]);
    expect(signs()).toEqual(["06:10", "08:00", "09:48"]);
    await userEvent.setup().click(screen.getByRole("button", { name: "1h" }));
    expect(signs()).toEqual(["08:00", "08:20"]); // not the one of 06:10, though they stayed until 08:30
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

  it("is fetched only on screen, once for every place that shows it, and released when the last one leaves", async () => {
    const show = observed();
    const { pictures } = stub(one);
    const { list } = await open();
    await waitFor(() => expect(picture(list)).toBeInTheDocument());
    await new Promise((r) => setTimeout(r, 30));
    expect(pictures).toHaveLength(0);
    show(strip(), true);
    await within(strip()).findByRole("img");
    show(list, true);
    await within(list).findByRole("img");
    expect(pictures).toHaveLength(1);
    show(strip(), false);
    await waitFor(() => expect(within(strip()).queryByRole("img")).toBeNull());
    expect(within(list).getByRole("img")).toHaveAttribute("src", blobs.made[0]);
    expect(blobs.held.size).toBe(1);
    show(list, false);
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
    expect(within(strip()).getByRole("heading", { name: "Persons (1)" })).toBeInTheDocument();
    expect(within(strip()).queryByTestId("person-picture")).toBeNull(); // one line, no empty places
    expect(within(strip()).queryByRole("toolbar")).toBeNull();
    expect(strip().querySelector("svg")).not.toBeNull();
    await user.hover(signAt("08:13"));
    expect(within(screen.getByTestId("person-peek")).getByTestId("person-picture")).toHaveAttribute("data-state", "locked");
    expect(within(list).getByText("Person detected")).toBeInTheDocument();
    expect(within(strip()).getByText(/Pictures stay hidden while the recordings are locked/)).toBeInTheDocument();
    expect(pictures).toHaveLength(0);
    await user.click(within(strip()).getByRole("button", { name: "Unlock" }));
    expect(screen.getByTestId("archive-locked")).toContainElement(document.activeElement as HTMLElement);
  });

  it("offers a member no unlock", async () => {
    stub({ ...one, encryption: "locked", role: "viewer" });
    const { list } = await open();
    await inState(list, "locked");
    expect(within(strip()).getByText(/Pictures stay hidden/)).toBeInTheDocument();
    expect(within(strip()).queryByRole("button", { name: "Unlock" })).toBeNull();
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
    expect(await within(strip()).findByRole("img")).toBeInTheDocument(); // the places are back without a reload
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
    expect(within(strip()).getByText("The picture could not be loaded.")).toBeInTheDocument();
    expect(within(list).getByText("Person detected")).toBeInTheDocument();
  });
});

describe("usePicture", () => {
  function Probe({ load, token }: { load: () => Promise<PictureAnswer>; token: string }) {
    return <p>{usePicture(useState<PictureShelf>(() => new Map())[0], "1", load, true, token).state}</p>;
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

describe("a picture shown in two places", () => {
  function Probe({ shelf, version = "1", load }: { shelf: PictureShelf; version?: string; load: (signal: AbortSignal) => Promise<PictureAnswer> }) {
    return <p>{usePicture(shelf, version, load, true, "tok").state}</p>;
  }

  it("is asked for again by the second when the first got no answer", async () => {
    vi.stubGlobal("URL", Object.assign(URL, { createObjectURL: () => "blob:x", revokeObjectURL: () => undefined }));
    const shelf: PictureShelf = new Map();
    const load = vi.fn<() => Promise<PictureAnswer>>().mockResolvedValueOnce({ state: "failed" }).mockResolvedValue({ state: "ok", picture: new Blob(["x"]) });
    const both = (second: boolean) => <><Probe shelf={shelf} load={load} />{second && <Probe shelf={shelf} load={load} />}</>;
    const { rerender } = render(both(false));
    await waitFor(() => expect(screen.getByText("failed")).toBeInTheDocument());
    rerender(both(true));
    await waitFor(() => expect(screen.getByText("shown")).toBeInTheDocument());
  });

  it("is not replaced by the late failure of the one before it", async () => {
    vi.stubGlobal("URL", Object.assign(URL, { createObjectURL: () => "blob:x", revokeObjectURL: () => undefined }));
    let late: (a: PictureAnswer) => void = () => undefined;
    const shelf: PictureShelf = new Map();
    const { rerender } = render(<Probe shelf={shelf} load={() => new Promise((r) => { late = r; })} />);
    rerender(<Probe shelf={shelf} version="2" load={async () => ({ state: "ok", picture: new Blob(["x"]) })} />);
    await waitFor(() => expect(screen.getByText("shown")).toBeInTheDocument());
    await act(async () => late({ state: "failed" }));
    expect(screen.getByText("shown")).toBeInTheDocument();
  });
});

describe("a picture that arrives after its row has gone", () => {
  it("is cancelled and never becomes a blob", async () => {
    const createObjectURL = vi.fn(() => "blob:x");
    vi.stubGlobal("URL", Object.assign(URL, { createObjectURL, revokeObjectURL: () => undefined }));
    let answer: (a: PictureAnswer) => void = () => undefined;
    let signal: AbortSignal | undefined;
    function Probe() {
      return <p>{usePicture(new Map(), "1", (s) => { signal = s; return new Promise((r) => { answer = r; }); }, true, "tok").state}</p>;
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
