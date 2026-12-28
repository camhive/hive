import { useEffect, useRef } from "react";
import { useTranslation } from "react-i18next";
import { clock, type TimelineMark } from "@/lib/archive";
import { useRoving } from "@/lib/useRoving";
import { centreInRow } from "@/lib/centreInRow";
import { LockIcon, PersonPicture, type PersonPictures } from "@/components/PersonEvent";

/**
 * The day's persons in sight (#267): their pictures in one row that scrolls
 * sideways, newest first, each a button that plays from there. `current` is
 * the one picked last, here, in the list or on the timeline. While the archive
 * is locked one line says how many there are and leads to the unlock (ADR-0019).
 * Nothing on a day without persons.
 */
export function PersonStrip({ marks, pictures, current, onPick }: { marks: TimelineMark[]; pictures: PersonPictures; current?: number; onPick: (m: TimelineMark) => void }) {
  const { t } = useTranslation();
  const box = useRef<HTMLDivElement>(null);
  const persons = marks.filter((m) => m.person).reverse();
  const { moveTo, button, onKeyDown } = useRoving(persons.map((m) => m.id));
  // Only the strip scrolls, not the page: on a phone the player would leave the screen.
  useEffect(() => {
    if (current === undefined) return;
    moveTo(current);
    const row = box.current;
    const tile = row?.querySelector<HTMLElement>(`[data-person="${current}"]`);
    if (!row || !tile) return;
    const inSight = tile.offsetLeft >= row.scrollLeft && tile.offsetLeft + tile.offsetWidth <= row.scrollLeft + row.clientWidth;
    if (!inSight) centreInRow(row, tile);
  }, [current, moveTo, pictures.locked]); // unlocked, the row is a new one
  if (persons.length === 0) return null;
  const title = <h3 className="eyebrow" id="persons-of-the-day">{t("archive.events.persons", { count: persons.length })}</h3>;
  if (pictures.locked) {
    return (
      <div className="flex flex-wrap items-center gap-x-3 text-sm muted" data-testid="persons">
        {title}
        <span className="flex items-center gap-1.5"><LockIcon />{t("archive.events.picturesLocked")}</span>
        {pictures.onUnlock && <button type="button" className="link min-h-11" onClick={pictures.onUnlock}>{t("encryption.unlock")}</button>}
      </div>
    );
  }
  return (
    <div className="space-y-1 text-sm" data-testid="persons">
      {title}
      <div ref={box} role="toolbar" aria-labelledby="persons-of-the-day" className="relative flex gap-2 overflow-x-auto p-1 -mx-1" onKeyDown={onKeyDown}>
        {persons.map((m) => {
          const time = clock(new Date(m.at));
          const picked = m.id === current;
          return (
            <button key={m.id} type="button" data-person={m.id} aria-label={t("archive.events.personAt", { time })} aria-current={picked || undefined}
              className={`flex-none rounded text-center tabular-nums cursor-pointer hover:bg-[var(--sunken)] ${picked ? "font-semibold ring-2 ring-[var(--fg)]" : ""}`}
              onClick={() => onPick(m)} {...button(m.id)}>
              <PersonPicture mark={m} pictures={pictures} size="tile" />
              <span className="block py-1">{time}</span>
            </button>
          );
        })}
      </div>
    </div>
  );
}
