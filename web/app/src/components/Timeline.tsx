import { useEffect, useMemo, useRef, useState, type KeyboardEvent, type MouseEvent, type PointerEvent, type RefObject } from "react";
import { useTranslation } from "react-i18next";
import { DAY_MS, MIN_SPAN, ZOOM_LEVELS, clock, clockSeconds, dayStart, ticks, withRoom, zoomAround, zoomWindow, type ActivityPoint, type TimelineMark } from "@/lib/archive";
import { useRoving } from "@/lib/useRoving";
import { PersonIcon, PersonPicture, type PersonPictures } from "@/components/PersonEvent";

type Props = {
  day: string;
  ranges: Array<[number, number]>;
  /** Motion spans, storage.low and status instants (ADR-0020), persons with their motion (ADR-0025). */
  events: TimelineMark[];
  position: Date | null;
  onSeek: (at: Date) => void;
  /** Activity and sound runs (ADR-0015); recorded spans turn pale behind them. */
  activity?: { video: ActivityPoint[][]; sound: ActivityPoint[][] };
  /** Takes the focus when shown, for a viewer who came for the recordings (#84). */
  focus?: boolean;
  /** The persons among `events`: their pictures, and what picking one does. */
  persons?: { pictures: PersonPictures; onPick: (m: TimelineMark) => void };
};

/** The i18n key naming an event kind; dots in kinds are not key separators. */
export function eventLabel(kind: string): string {
  return `archive.events.kinds.${kind.replaceAll(".", "_")}`;
}

/** A pointer gesture on the bar: a drag from `start`, or a pinch once two pointers are down. */
type Gesture = {
  pointers: Map<number, number>; // pointer id → clientX
  startX: number;
  start: number; // the time under the playhead when the drag began
  moved: boolean;
  pinch?: { dist: number; window: [number, number] };
};

/** The person whose sign is at the target of an event. */
function personAt(target: EventTarget): number | undefined {
  const id = target instanceof Element ? target.closest<HTMLElement>("[data-person]")?.dataset.person : undefined;
  return id === undefined ? undefined : Number(id);
}

/** Pixels a pointer moves before a press becomes a drag. */
const DRAG_SLOP = 4;

/** Pixels from one person's sign to the next: its width and a gap. */
const PERSON_PX = 18;

/**
 * One day of footage as a ruler: recorded spans, activity waves, events, the
 * playhead and a large readout of its time. Zoomed in, the window follows
 * the playhead and dragging pulls the footage under it; over the whole day a
 * drag moves the playhead. A click seeks to that spot, the wheel or two
 * fingers zoom around the pointer, the arrow keys step a minute (ten with
 * Shift) and + / − zoom. The signs of persons lie over the bar, as buttons of
 * their own: a slider cannot hold any.
 */
export function Timeline({ day, ranges, events, position, onSeek, activity, focus, persons }: Props) {
  const { t } = useTranslation();
  const d0 = dayStart(day).getTime();
  const [span, setSpan] = useState<number>(DAY_MS);
  const [center, setCenter] = useState<number | null>(null); // where the user left the view
  const [follow, setFollow] = useState(true); // the view follows the playhead
  const [hover, setHover] = useState<number | null>(null);
  const [target, setTarget] = useState<number | null>(null); // the time a drag would seek to
  const bar = useRef<HTMLDivElement>(null); // the ruler and the signs over it: all pointer work
  const slider = useRef<HTMLDivElement>(null);
  const pressed = useRef<number | undefined>(undefined); // the person a press began on; the slider gets its click
  const gesture = useRef<Gesture | null>(null);
  // Once, when shown; without scrolling, so a phone keeps the player on screen.
  useEffect(() => { if (focus) slider.current?.focus({ preventScroll: true }); }, []); // eslint-disable-line react-hooks/exhaustive-deps
  const dragged = useRef(false); // swallow the click that ends a drag
  const pos = position?.getTime() ?? null;
  const head = target ?? pos;
  const [from, to] = useMemo(() => zoomWindow(dayStart(day), span, target ?? (follow ? pos : center ?? pos)), [day, span, target, follow, pos, center]);
  const [width, setWidth] = useState<number | undefined>(undefined);
  const marks = useMemo(() => ticks([from, to], width), [from, to, width]);
  const pct = (ms: number) => `${((ms - from) / (to - from)) * 100}%`;
  const visible = (a: number, b: number) => b > from && a < to;
  const inDay = (ms: number) => Math.min(Math.max(ms, d0), d0 + DAY_MS - 1);
  const profiled = (activity?.video.length ?? 0) > 0;
  // Waves in a 1000 × 100 box stretched over the bar; y grows downwards.
  const x = (ms: number) => (((ms - from) / (to - from)) * 1000).toFixed(1);
  const shownRuns = (runs: ActivityPoint[][] | undefined) => (runs ?? []).filter((r) => r.length > 0 && visible(r[0]!.at, r[r.length - 1]!.at));
  const area = (r: ActivityPoint[]) => `M${x(r[0]!.at)},100 ${r.map((p) => `L${x(p.at)},${(100 - p.v * 92).toFixed(1)}`).join(" ")} L${x(r[r.length - 1]!.at)},100 Z`;
  const line = (r: ActivityPoint[]) => r.map((p, k) => `${k ? "L" : "M"}${x(p.at)},${(100 - p.v * 92).toFixed(1)}`).join(" ");
  const fractionAt = (clientX: number) => {
    const r = bar.current?.getBoundingClientRect();
    return r?.width ? Math.min(1, Math.max(0, (clientX - r.left) / r.width)) : 0;
  };
  const timeAtX = (clientX: number, [a, b]: [number, number] = [from, to]) => a + fractionAt(clientX) * (b - a);
  const drawn = withRoom(events, width ? (PERSON_PX * (to - from)) / width : 0).filter((e) => visible(e.at, e.person ? e.at : e.end ?? e.at));
  const barWidth = () => bar.current?.getBoundingClientRect().width || 1;

  function zoom(anchor: number, factor: number, window: [number, number] = [from, to]) {
    const [s, c] = zoomAround(dayStart(day), window, anchor, factor);
    setSpan(s);
    setCenter(c);
    setFollow(false);
  }

  function pickSpan(z: number) {
    setSpan(z);
    setFollow(true);
  }

  function seek(at: number) {
    setFollow(true);
    onSeek(new Date(at));
  }

  const onKey = (e: KeyboardEvent<HTMLElement>) => {
    if (e.key === "+" || e.key === "=") zoom(pos ?? (from + to) / 2, 0.5);
    if (e.key === "-") zoom(pos ?? (from + to) / 2, 2);
    if (!pos) return;
    const step = e.shiftKey ? 600_000 : 60_000;
    if (e.key === "ArrowRight") seek(Math.min(pos + step, d0 + DAY_MS - 1));
    if (e.key === "ArrowLeft") seek(Math.max(pos - step, d0));
  };

  const onPointerDown = (e: PointerEvent<HTMLElement>) => {
    if (e.pointerType === "mouse" && e.button !== 0) return;
    slider.current?.setPointerCapture?.(e.pointerId);
    dragged.current = false;
    pressed.current = personAt(e.target);
    const g: Gesture = (gesture.current ??= { pointers: new Map<number, number>(), startX: e.clientX, start: pos ?? (from + to) / 2, moved: false });
    g.pointers.set(e.pointerId, e.clientX);
    if (g.pointers.size === 2) {
      const [a, b] = [...g.pointers.values()] as [number, number];
      g.pinch = { dist: Math.abs(a - b) || 1, window: [from, to] };
      g.moved = true;
      setTarget(null);
    }
  };

  const onPointerMove = (e: PointerEvent<HTMLElement>) => {
    const g = gesture.current;
    if (!g?.pointers.has(e.pointerId)) {
      if (e.pointerType === "mouse") setHover(timeAtX(e.clientX));
      return;
    }
    g.pointers.set(e.pointerId, e.clientX);
    if (g.pinch) {
      if (g.pointers.size < 2) return;
      const [a, b] = [...g.pointers.values()] as [number, number];
      zoom(timeAtX((a + b) / 2, g.pinch.window), g.pinch.dist / (Math.abs(a - b) || 1), g.pinch.window);
      return;
    }
    const dx = e.clientX - g.startX;
    if (!g.moved && Math.abs(dx) < DRAG_SLOP) return;
    g.moved = true;
    setHover(null);
    // Over the whole day the playhead follows the pointer; zoomed in, the footage does.
    const sign = span >= DAY_MS ? 1 : -1;
    setTarget(inDay(g.start + (sign * dx * span) / barWidth()));
  };

  const onPointerUp = (e: PointerEvent<HTMLElement>) => {
    const g = gesture.current;
    if (!g?.pointers.delete(e.pointerId) || g.pointers.size > 0) return;
    gesture.current = null;
    dragged.current = g.moved;
    if (target !== null && !g.pinch && e.type === "pointerup") seek(target);
    setTarget(null);
  };

  const onClick = (e: MouseEvent<HTMLElement>) => {
    if (dragged.current) {
      dragged.current = false;
      return;
    }
    const id = pressed.current ?? personAt(e.target);
    pressed.current = undefined;
    const person = drawn.find((m) => m.person && m.id === id);
    if (person && persons) {
      setFollow(true);
      persons.onPick(person);
    } else seek(timeAtX(e.clientX));
  };

  // The wheel zooms around the pointer (and pans sideways on a trackpad). It
  // needs a non-passive listener to keep the page from scrolling, so it is
  // added by hand and reads the current state through a ref.
  const onWheel = useRef<(e: WheelEvent) => void>(() => undefined);
  onWheel.current = (e) => {
    if (Math.abs(e.deltaX) > Math.abs(e.deltaY)) {
      if (span >= DAY_MS) return;
      e.preventDefault();
      setCenter(inDay((from + to) / 2 + (e.deltaX * span) / barWidth()));
      setFollow(false);
      return;
    }
    if ((e.deltaY < 0 && span <= MIN_SPAN) || (e.deltaY > 0 && span >= DAY_MS) || e.deltaY === 0) return;
    e.preventDefault();
    zoom(timeAtX(e.clientX), Math.exp(e.deltaY * 0.003));
  };
  useEffect(() => {
    const el = bar.current;
    if (!el || typeof ResizeObserver === "undefined") return;
    const ro = new ResizeObserver(([entry]) => setWidth(entry?.contentRect.width || undefined));
    ro.observe(el);
    return () => ro.disconnect();
  }, []);
  useEffect(() => {
    const el = bar.current;
    if (!el) return;
    const listener = (e: WheelEvent) => onWheel.current(e);
    el.addEventListener("wheel", listener, { passive: false });
    return () => el.removeEventListener("wheel", listener);
  }, []);

  return (
    <div className="space-y-1 select-none">
      <div className="grid grid-cols-[1fr_auto_1fr] items-center gap-2 text-xs">
        <span className="muted" data-testid="window">{clock(new Date(from))} – {to >= d0 + DAY_MS ? "24:00" : clock(new Date(to))}</span>
        <span className="text-base font-semibold tabular-nums" data-testid="readout" aria-live="off">{head !== null ? clockSeconds(new Date(head)) : "--:--:--"}</span>
        <div role="group" aria-label={t("archive.zoom")} className="seg seg-sm justify-self-end">
          {ZOOM_LEVELS.map((z) => (
            <button key={z} type="button" aria-pressed={span === z} onClick={() => pickSpan(z)}>
              {z >= DAY_MS ? "24h" : `${z / 3_600_000}h`}
            </button>
          ))}
        </div>
      </div>

      <div ref={bar} className="relative touch-none" data-testid="timeline"
        onClick={onClick} onPointerDown={onPointerDown} onPointerMove={onPointerMove} onPointerUp={onPointerUp} onPointerCancel={onPointerUp} onPointerLeave={() => setHover(null)}
        onKeyDownCapture={() => { dragged.current = false; pressed.current = undefined; /* a finger's drag ends without the click that takes these */ }}>
        <div ref={slider} role="slider" tabIndex={0} aria-label={t("archive.timeline")} aria-valuemin={0} aria-valuemax={24} aria-valuenow={pos ? ((pos - d0) / DAY_MS) * 24 : 0}
          aria-valuetext={position ? clock(position) : undefined}
          className={`relative h-20 rounded-lg overflow-hidden ${target !== null ? "cursor-grabbing" : span < DAY_MS ? "cursor-grab" : "cursor-crosshair"}`}
          style={{ background: "var(--sunken)" }} onKeyDown={onKey}>
          {/* footage */}
          {ranges.filter(([a, b]) => visible(a, b)).map(([a, b]) => (
            <span key={a} className="absolute top-2 bottom-7 rounded-sm" style={{ left: pct(Math.max(a, from)), width: `calc(${pct(Math.min(b, to))} - ${pct(Math.max(a, from))})`, background: profiled ? "var(--accent-soft)" : "var(--accent)" }} data-testid="segment" />
          ))}
          {profiled && (
            <div className="absolute inset-x-0 top-2 bottom-7 pointer-events-none" aria-hidden="true">
              <svg className="w-full h-full" viewBox="0 0 1000 100" preserveAspectRatio="none">
                {shownRuns(activity?.video).map((r) => <path key={r[0]!.at} d={area(r)} fill="var(--accent)" data-testid="activity-video" />)}
                {shownRuns(activity?.sound).map((r) => <path key={r[0]!.at} d={line(r)} fill="none" stroke="var(--accent-text)" strokeWidth={1.5} vectorEffect="non-scaling-stroke" data-testid="activity-sound" />)}
              </svg>
            </div>
          )}
          {/* events */}
          {drawn.filter((e) => !e.person).map((e) => {
            const title = `${clock(new Date(e.at))} ${t(eventLabel(e.kind))}`;
            if (e.kind === "motion") { // a band under the footage, as long as the motion lasted
              const a = Math.max(e.at, from);
              const b = Math.min(e.end ?? e.at, to);
              return <span key={e.id} className="absolute bottom-5 h-2 rounded-sm" style={{ left: pct(a), width: `max(2px, calc(${pct(b)} - ${pct(a)}))`, background: "var(--danger)" }} data-testid="event" data-kind={e.kind} title={title} />;
            }
            if (e.kind === "storage.low" || e.kind === "disk.failing" || e.kind === "disk.failed") { // the whole hive: a line across the bar where it began
              return <span key={e.id} className="absolute top-0 bottom-5 w-0.5" style={{ left: pct(Math.max(e.at, from)), background: "var(--danger)", opacity: 0.7 }} data-testid="event" data-kind={e.kind} title={title} />;
            }
            return <span key={e.id} className="absolute bottom-5 w-0.5 h-3 rounded-sm" style={{ left: pct(e.at), background: "var(--muted)" }} data-testid="event" data-kind={e.kind} title={title} />;
          })}
          {/* ruler */}
          <div className="absolute inset-x-0 bottom-0 h-5 border-t" style={{ borderColor: "var(--border)", background: "var(--card)" }}>
            {marks.map((m) => (
              <span key={m.at} className="absolute top-0" style={{ left: pct(m.at) }}>
                <span className="block w-px" style={{ height: m.major ? 8 : 4, background: "var(--muted)" }} />
                {m.label && <span className="absolute top-1.5 -translate-x-1/2 text-[10px] leading-none muted whitespace-nowrap">{m.label}</span>}
              </span>
            ))}
          </div>
          {/* hover readout */}
          {hover !== null && target === null && (
            <span className="absolute top-0 bottom-5 w-px pointer-events-none" style={{ left: pct(hover), background: "var(--fg)", opacity: 0.4 }}>
              <span className="absolute top-1 left-1 text-[10px] px-1 rounded pointer-events-none" style={{ background: "var(--card)", color: "var(--fg)" }}>{clock(new Date(hover))}</span>
            </span>
          )}
          {/* playhead */}
          {head !== null && visible(head, head) && (
            <span className="absolute top-0 bottom-0 w-0.5 pointer-events-none" style={{ left: pct(head), background: "var(--fg)" }} data-testid="playhead">
              <span className="absolute top-1 left-1 text-[10px] font-semibold px-1.5 py-0.5 rounded tabular-nums" style={{ background: "var(--fg)", color: "var(--bg)" }}>{clock(new Date(head))}</span>
            </span>
          )}
        </div>
        {persons && <PersonSigns marks={drawn.filter((e) => e.person)} at={(ms) => (ms - from) / (to - from)} pictures={persons.pictures} pressed={pressed} />}
      </div>
      {ranges.length === 0 && <p className="muted text-xs">{t("archive.noFootage")}</p>}
      {profiled && (
        <p className="muted text-[11px] flex gap-4" data-testid="activity-legend">
          <span className="inline-flex items-center gap-1.5"><span className="inline-block w-3 h-2 rounded-sm" style={{ background: "var(--accent)" }} />{t("archive.activity")}</span>
          {(activity?.sound.length ?? 0) > 0 && <span className="inline-flex items-center gap-1.5"><span className="inline-block w-3 h-0.5" style={{ background: "var(--accent-text)" }} />{t("archive.soundLevel")}</span>}
        </p>
      )}
    </div>
  );
}

/**
 * The signs of persons, each on its motion's band where the person was first
 * seen (ADR-0025). Under the mouse and on keyboard focus one shows its
 * picture, until the page scrolls. A tap does not: it plays at once like a
 * click, and the picture is in the strip below, where no finger lies on it.
 * Clicks are the bar's. `at` is a moment's place on the bar, 0..1.
 */
function PersonSigns({ marks, at, pictures, pressed }: { marks: TimelineMark[]; at: (ms: number) => number; pictures: PersonPictures; pressed: RefObject<number | undefined> }) {
  const { t } = useTranslation();
  const [peek, setPeek] = useState<{ id: number; room: number } | undefined>(undefined);
  const box = useRef<HTMLDivElement>(null);
  const { button, onKeyDown } = useRoving(marks.map((m) => m.id));
  const shown = marks.find((m) => m.id === peek?.id);
  const show = (m: TimelineMark) => setPeek({ id: m.id, room: window.innerHeight - (box.current?.getBoundingClientRect().bottom ?? 0) });
  const hide = () => setPeek(undefined);
  useEffect(() => {
    if (!peek) return;
    // From the next frame on: focusing a sign out of sight scrolls the page to it first.
    const next = requestAnimationFrame(() => window.addEventListener("scroll", hide));
    return () => { cancelAnimationFrame(next); window.removeEventListener("scroll", hide); };
  }, [peek]);
  if (marks.length === 0) return null;
  return (
    <div ref={box} role="toolbar" aria-label={t("archive.events.personsOnTimeline")} className="absolute inset-0 pointer-events-none"
      onKeyDown={(e) => { if (e.key === "Escape") hide(); else onKeyDown(e); }}>
      {marks.map((m) => {
        const { tabIndex, onFocus } = button(m.id);
        return (
          <button key={m.id} type="button" tabIndex={tabIndex} data-person={m.id} data-testid="event" data-kind={m.kind} aria-label={t("archive.events.personSign", { time: clock(new Date(m.at)) })}
            className="absolute bottom-5 -translate-x-1/2 rounded-full p-0.5 cursor-pointer pointer-events-auto hover:scale-125 focus-visible:scale-125 pointer-coarse:after:absolute pointer-coarse:after:-inset-x-1 pointer-coarse:after:-top-2 pointer-coarse:after:-bottom-5"
            style={{ left: `${at(m.at) * 100}%`, background: "var(--card)", color: "var(--fg)" }}
            onPointerEnter={(e) => { if (e.pointerType !== "touch") show(m); }} onPointerLeave={hide}
            onFocus={(e) => { onFocus(); if (pressed.current !== m.id) show(m); }} onBlur={hide}>
            <PersonIcon size={12} />
          </button>
        );
      })}
      {peek && shown && <Peek mark={shown} pictures={pictures} at={at(shown.at)} room={peek.room} />}
    </div>
  );
}

/**
 * The picture of a sign: beside it, hanging from the bar over what lies below,
 * and raised only as far as the end of the window demands, so that it stays
 * off the video. `room` is the height of the window below the bar.
 */
function Peek({ mark, pictures, at, room }: { mark: TimelineMark; pictures: PersonPictures; at: number; room: number }) {
  const beside = at < 0.5 ? { left: `calc(${at * 100}% + 14px)` } : { right: `calc(${(1 - at) * 100}% + 14px)` };
  return (
    <div className="absolute z-10 top-full rounded-lg p-1 border shadow-lg text-xs" data-testid="person-peek"
      style={{ ...beside, transform: `translateY(min(4px, calc(${room - 2}px - 100%)))`, background: "var(--elev)", borderColor: "var(--border-strong)" }}>
      <PersonPicture mark={mark} pictures={pictures} size={pictures.locked ? "row" : "tile"} />
      <span className="absolute left-2 bottom-2 px-1.5 rounded tabular-nums" style={{ background: "var(--card)", color: "var(--fg)" }}>{clock(new Date(mark.at))}</span>
    </div>
  );
}
