import { useState } from "react";
import { useTranslation } from "react-i18next";
import { clock, type TimelineMark } from "@/lib/archive";
import { eventLabel } from "@/components/Timeline";
import { PersonIcon, PersonPicture, type PersonPictures } from "@/components/PersonEvent";

/** How long an ended event lasted, in the reader's language: "12 sec", "5 min", "2 hr". */
export function lasted(ms: number, lang: string): string {
  const [value, unit] = ms < 60_000 ? [Math.max(1, Math.round(ms / 1000)), "second"] : ms < 3_600_000 ? [Math.round(ms / 60_000), "minute"] : [Math.round(ms / 360_000) / 10, "hour"];
  return new Intl.NumberFormat(lang, { style: "unit", unit, unitDisplay: "short" }).format(value);
}

/**
 * The day's events under the timeline, newest first (ADR-0020): motion with
 * how long it lasted and where it came from, storage.low, camera status; and,
 * with `pictures`, persons with the motion they were seen in as one row
 * (ADR-0025). Picking one plays the recording from its start.
 */
export function EventList({ marks, onSeek, pictures }: { marks: TimelineMark[]; onSeek: (at: Date) => void; pictures?: PersonPictures }) {
  const { t } = useTranslation();
  const [onlyPersons, setOnlyPersons] = useState(false);
  if (marks.length === 0) return null;
  const persons = marks.filter((m) => m.person);
  const filtered = !!pictures && onlyPersons;
  const newest = [...(filtered ? persons : marks)].reverse();
  return (
    <details className="text-sm" data-testid="events">
      <summary className="muted cursor-pointer select-none">{t("archive.events.title", { count: marks.length })}</summary>
      {pictures && (
        <div role="group" aria-label={t("archive.events.show")} className="seg seg-sm mt-2">
          <button type="button" aria-pressed={!onlyPersons} onClick={() => setOnlyPersons(false)}>{t("archive.events.all")}</button>
          <button type="button" aria-pressed={onlyPersons} onClick={() => setOnlyPersons(true)}>{t("archive.events.persons", { count: persons.length })}</button>
        </div>
      )}
      {pictures?.locked && persons.length > 0 && (
        <p className="mt-2 flex flex-wrap items-center gap-x-3 muted">
          {t("archive.events.picturesLocked")}
          {pictures.onUnlock && <button type="button" className="link min-h-11" onClick={pictures.onUnlock}>{t("encryption.unlock")}</button>}
        </p>
      )}
      {newest.length === 0 && <p className="mt-2 muted">{t("archive.events.noPerson")}</p>}
      <ul className={`mt-2 overflow-auto divide-y divide-[var(--border)] ${persons.length > 0 ? "max-h-96" : "max-h-56"}`}>
        {newest.map((m) => (
          <li key={m.id}>
            <button type="button" className="w-full text-left py-1.5 flex flex-wrap gap-x-3 hover:bg-[var(--sunken)]" onClick={() => onSeek(new Date(m.at))}>
              {m.person && pictures ? <PersonRow mark={m} pictures={pictures} /> : <PlainRow mark={m} />}
            </button>
          </li>
        ))}
      </ul>
    </details>
  );
}

/** Time, kind, how long and, for motion, who saw it. */
function PlainRow({ mark: m }: { mark: TimelineMark }) {
  const { t } = useTranslation();
  return (
    <>
      <span className="tabular-nums">{clock(new Date(m.at))}</span>
      <span className="font-medium">{t(eventLabel(m.kind), { defaultValue: m.kind })}</span>
      <Course mark={m} />
    </>
  );
}

/** The person first, with the time they were seen; the motion Event is the line below. */
function PersonRow({ mark: m, pictures }: { mark: TimelineMark; pictures: PersonPictures }) {
  const { t } = useTranslation();
  const motion = m.person?.motion;
  return (
    <>
      <PersonPicture mark={m} pictures={pictures} />
      <span className="flex-1 min-w-0 self-center space-y-0.5">
        <span className="flex flex-wrap gap-x-3">
          <span className="tabular-nums">{clock(new Date(m.at))}</span>
          <span className="inline-flex items-center gap-1.5 font-medium" data-testid="person-badge"><PersonIcon size={14} />{t(eventLabel(m.kind))}</span>
        </span>
        <span className="flex flex-wrap gap-x-3">
          {motion && <span className="muted">{t("archive.events.motionFrom", { time: clock(new Date(motion.at)) })}</span>}
          <Course mark={motion ?? m} />
        </span>
      </span>
    </>
  );
}

function Course({ mark: m }: { mark: TimelineMark }) {
  const { t, i18n } = useTranslation();
  return (
    <>
      {m.ongoing ? <span className="muted">{t("archive.events.ongoing")}</span> : m.end !== undefined && <span className="muted">{lasted(m.end - m.at, i18n.language)}</span>}
      {m.source && <span className="muted">{t(`archive.events.source.${m.source}`, { defaultValue: "" })}</span>}
    </>
  );
}
