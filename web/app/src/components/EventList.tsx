import { useLayoutEffect, useRef, useState, type FocusEvent, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { clock, type TimelineMark } from "@/lib/archive";
import { commonSource, eventRows, holds, hourLabel, type EventRow } from "@/lib/eventRows";
import { eventLabel } from "@/components/Timeline";
import { PersonIcon, PersonPicture, type PersonPictures } from "@/components/PersonEvent";

/** How long an ended event lasted, in the reader's language: "12 sec", "5 min", "2 hr". */
export function lasted(ms: number, lang: string): string {
  const [value, unit] = ms < 60_000 ? [Math.max(1, Math.round(ms / 1000)), "second"] : ms < 3_600_000 ? [Math.round(ms / 60_000), "minute"] : [Math.round(ms / 360_000) / 10, "hour"];
  return new Intl.NumberFormat(lang, { style: "unit", unit, unitDisplay: "short" }).format(value);
}

/**
 * The day's events under the timeline, newest first (ADR-0020): storage.low
 * and camera status, motion gathered by the hour (#267); and, with `pictures`,
 * persons with the motion they were seen in as one row (ADR-0025). Picking one
 * plays the recording from there.
 */
export function EventList({ marks, onPick, pictures }: { marks: TimelineMark[]; onPick: (m: TimelineMark) => void; pictures?: PersonPictures }) {
  const { t } = useTranslation();
  const [onlyPersons, setOnlyPersons] = useState(false);
  const persons = marks.filter((m) => m.person);
  const rows = eventRows(pictures && onlyPersons ? persons : marks);
  const keepsFocus = useKeptFocus(rows);
  if (marks.length === 0) return null;
  const source = commonSource(marks);
  const once = source && t(`archive.events.sourceOfAll.${source}`, { defaultValue: "" });
  const single = (m: TimelineMark) => (
    <li key={m.id}>
      <button type="button" className={ROW} data-row={m.id} onClick={() => onPick(m)}>
        {m.person && pictures ? <PersonRow mark={m} pictures={pictures} withSource={!once} /> : <PlainRow mark={m} withSource={!once} />}
      </button>
    </li>
  );
  return (
    <details className="text-sm" data-testid="events">
      <summary className="muted cursor-pointer select-none">{t("archive.events.title", { count: marks.length })}</summary>
      {pictures && (
        <div role="group" aria-label={t("archive.events.show")} className="seg seg-sm mt-2">
          <button type="button" aria-pressed={!onlyPersons} onClick={() => setOnlyPersons(false)}>{t("archive.events.all")}</button>
          <button type="button" aria-pressed={onlyPersons} onClick={() => setOnlyPersons(true)}>{t("archive.events.persons", { count: persons.length })}</button>
        </div>
      )}
      {once && <p className="mt-2 muted">{once}</p>}
      {rows.length === 0 && <p className="mt-2 muted">{t("archive.events.noPerson")}</p>}
      <ul {...keepsFocus} className="mt-2 overflow-auto divide-y divide-[var(--border)] max-h-96">
        {rows.map((r) => ("mark" in r ? single(r.mark) : <HourRow key={keyOf(r)} row={r} withSource={!once}>{r.motions.map(single)}</HourRow>))}
      </ul>
    </details>
  );
}

/** The key of a row, and what its button carries as `data-row`. */
const keyOf = (r: EventRow) => ("mark" in r ? String(r.mark.id) : `hour ${r.from}`);

/**
 * The list is read again every minute, and an event can move into another row
 * then: motion ends or gets a neighbour and is gathered, or a person is found
 * in it. The button that had the focus is gone; the one that holds the event
 * now takes it.
 */
function useKeptFocus(rows: EventRow[]) {
  const list = useRef<HTMLUListElement>(null);
  const had = useRef<{ button: HTMLElement; event: number } | undefined>(undefined);
  useLayoutEffect(() => {
    if (!had.current || had.current.button.isConnected) return;
    const { event } = had.current;
    had.current = undefined;
    const row = rows.find((r) => holds(r, event));
    const button = (key: string | undefined) => list.current?.querySelector<HTMLElement>(`[data-row="${key}"]`);
    (button(String(event)) ?? button(row && keyOf(row)))?.focus({ preventScroll: true });
  });
  return {
    ref: list,
    onFocus: (e: FocusEvent<HTMLElement>) => {
      const row = rows.find((r) => keyOf(r) === e.target.dataset.row);
      had.current = { button: e.target, event: row && "motions" in row ? row.motions[0]!.id : Number(e.target.dataset.row) };
    },
    onBlur: () => { had.current = undefined; }, // not called for a button that is taken away
  };
}

const ROW = "w-full text-left py-1.5 pointer-coarse:min-h-11 flex flex-wrap items-center gap-x-3 hover:bg-[var(--sunken)]";

/** The motion of an hour: how many, how long together; opens to the single events. */
function HourRow({ row, withSource, children }: { row: Extract<EventRow, { motions: TimelineMark[] }>; withSource: boolean; children: ReactNode }) {
  const { t, i18n } = useTranslation();
  const [open, setOpen] = useState(false);
  return (
    <li>
      <button type="button" aria-expanded={open} className={ROW} data-row={keyOf(row)} onClick={() => setOpen((v) => !v)}>
        <span className="tabular-nums">{hourLabel(row.motions[0]!.at, i18n.language)}</span>
        <span className="font-medium">{t("archive.events.motions", { count: row.motions.length })}</span>
        <span className="muted">{t("archive.events.total", { time: lasted(row.total, i18n.language) })}</span>
        {withSource && <Source of={row.source} />}
        <svg className={`ml-auto mr-1 muted ${open ? "rotate-180" : ""}`} width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" aria-hidden="true"><path d="m6 9 6 6 6-6" /></svg>
      </button>
      {open && <ul className="pl-4 border-t border-[var(--border)] divide-y divide-[var(--border)]">{children}</ul>}
    </li>
  );
}

/** Time, kind, how long and, for motion, who saw it unless that is said for the whole day. */
function PlainRow({ mark: m, withSource }: { mark: TimelineMark; withSource: boolean }) {
  const { t } = useTranslation();
  return (
    <>
      <span className="tabular-nums">{clock(new Date(m.at))}</span>
      <span className="font-medium">{t(eventLabel(m.kind), { defaultValue: m.kind })}</span>
      <Course mark={m} withSource={withSource} />
    </>
  );
}

/** The person first, with the time they were seen; the motion Event is the line below. */
function PersonRow({ mark: m, pictures, withSource }: { mark: TimelineMark; pictures: PersonPictures; withSource: boolean }) {
  const { t } = useTranslation();
  const motion = m.person?.motion;
  return (
    <>
      <PersonPicture mark={m} pictures={pictures} size="row" />
      <span className="flex-1 min-w-0 self-center space-y-0.5">
        <span className="flex flex-wrap gap-x-3">
          <span className="tabular-nums">{clock(new Date(m.at))}</span>
          <span className="inline-flex items-center gap-1.5 font-medium" data-testid="person-badge"><PersonIcon size={14} />{t(eventLabel(m.kind))}</span>
        </span>
        <span className="flex flex-wrap gap-x-3">
          {motion && <span className="muted">{t("archive.events.motionFrom", { time: clock(new Date(motion.at)) })}</span>}
          <Course mark={motion ?? m} withSource={withSource} />
        </span>
      </span>
    </>
  );
}

function Course({ mark: m, withSource }: { mark: TimelineMark; withSource: boolean }) {
  const { t, i18n } = useTranslation();
  return (
    <>
      {m.ongoing ? <span className="muted">{t("archive.events.ongoing")}</span> : m.end !== undefined && <span className="muted">{lasted(m.end - m.at, i18n.language)}</span>}
      {withSource && <Source of={m.source} />}
    </>
  );
}

function Source({ of }: { of?: string }) {
  const { t } = useTranslation();
  return of ? <span className="muted">{t(`archive.events.source.${of}`, { defaultValue: "" })}</span> : null;
}
