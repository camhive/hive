// The event list's rows (#267): what stands alone, and motion without a
// person gathered by the hour. By the hour and not by bursts of motions close
// together: a windy day of 300 motions makes 102 bursts at gaps of 5 minutes,
// a street all day a single one; hours never make more than a day has.
import type { TimelineMark } from "./archive";

/** One event, or the motion of an hour from `from` on, newest first, `total` ms long together. */
export type EventRow = { mark: TimelineMark } | { from: number; motions: TimelineMark[]; total: number; source?: string };

/** How far before a person's first sighting playback begins. The hive looks at most every 2.5 s, so this shows them walk in. */
const PERSON_LEAD_MS = 5_000;
const HOUR_MS = 3_600_000;

/** Where the recording is played from when an event is picked. */
export function momentOf(m: TimelineMark): Date {
  return new Date(m.person ? m.at - PERSON_LEAD_MS : m.at);
}

/** The start of the hour `ms` is in, on the browser's clock; the hour that comes twice in autumn is two. */
function hourOf(ms: number): number {
  const d = new Date(ms);
  return ms - (d.getMinutes() * 60 + d.getSeconds()) * 1000 - d.getMilliseconds();
}

/** The hour a row stands for, "02:00 – 03:00", by the clock at `ms`; the hour that comes twice in autumn with its time zone. */
export function hourLabel(ms: number, lang: string): string {
  const hour = new Date(ms).getHours();
  const full = (h: number) => `${String(h).padStart(2, "0")}:00`;
  const twice = [-HOUR_MS, HOUR_MS].some((d) => new Date(ms + d).getHours() === hour);
  const zone = twice && new Intl.DateTimeFormat(lang, { timeZoneName: "short" }).formatToParts(ms).find((p) => p.type === "timeZoneName")?.value;
  return `${full(hour)} – ${full(hour + 1)}${zone ? ` ${zone}` : ""}`;
}

/** Whether an event is in a row: as its event, as the motion of its person, or among its hour's motion. */
export function holds(row: EventRow, event: number): boolean {
  return "mark" in row ? row.mark.id === event || row.mark.person?.motion?.id === event : row.motions.some((m) => m.id === event);
}

/** The source all of these share, if they do. */
function sharedSource(motions: TimelineMark[]): string | undefined {
  const source = motions[0]?.source;
  return motions.every((m) => m.source === source) ? source : undefined;
}

/** Whether a mark can be gathered with others of its hour: motion that has ended and in which no person was seen. */
const gathers = (m: TimelineMark) => m.kind === "motion" && !m.ongoing;

/**
 * Newest hour first. In each, what stands alone, newest first: persons,
 * everything that is not motion, motion still going on, and a motion that is
 * the only one of its hour; then the hour's motion as one row.
 */
export function eventRows(marks: TimelineMark[]): EventRow[] {
  const hours = new Map<number, TimelineMark[]>();
  for (const m of [...marks].sort((a, b) => b.at - a.at || b.id - a.id)) {
    const from = hourOf(m.at);
    hours.set(from, [...(hours.get(from) ?? []), m]);
  }
  return [...hours].flatMap(([from, hour]): EventRow[] => {
    const motions = hour.filter(gathers);
    if (motions.length < 2) return hour.map((mark) => ({ mark }));
    const total = motions.reduce((sum, m) => sum + Math.max(0, (m.end ?? m.at) - m.at), 0);
    return [...hour.filter((m) => !gathers(m)).map((mark) => ({ mark })), { from, motions, total, source: sharedSource(motions) }];
  });
}

/** The source of every motion of the day when several share one; then it is said once, not in every row. */
export function commonSource(marks: TimelineMark[]): string | undefined {
  const motions = new Set(marks.map((m) => (m.kind === "motion" ? m : m.person?.motion)).filter((m) => m !== undefined));
  return motions.size > 1 ? sharedSource([...motions]) : undefined;
}
