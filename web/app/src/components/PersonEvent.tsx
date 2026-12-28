import { useRef } from "react";
import { useTranslation } from "react-i18next";
import type { HiveClient } from "@camhive/api";
import { clock, type TimelineMark } from "@/lib/archive";
import type { Hive } from "@/lib/hives";
import { useDetectionPause, usePicture, type PictureAnswer, type PictureShelf } from "@/lib/persons";
import { useOnScreen } from "@/lib/useOnScreen";

/** What the camera page needs to show pictures of persons. */
export type PersonPictures = {
  /** Fetches the picture of an Event from the hive. */
  load: (event: number, signal: AbortSignal) => Promise<PictureAnswer>;
  /** What is shown now, shared by the places that show the same person. */
  shelf: PictureShelf;
  /** The access token `load` uses now. */
  token: string;
  /** Grows when footage was deleted, and pictures with it: what is shown must be asked for again. */
  epoch: number;
  locked: boolean;
  /** Leads to the unlock, for those who may (ADR-0019). */
  onUnlock?: () => void;
};

/** Head and shoulders, the sign of a detected person in the list and on the timeline. */
export function PersonIcon({ size }: { size: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
      <circle cx="12" cy="7" r="5" /><path d="M2.5 22a9.5 8.5 0 0 1 19 0z" />
    </svg>
  );
}

/** The place of a picture. The hive stores at most 320 px on the long side; what is smaller than its place stays small. */
const PLACE = { row: "w-16 h-16", tile: "w-32 h-40 sm:w-40 sm:h-52" };

/**
 * The picture of a detected person (ADR-0025): fetched when its place comes on
 * screen, released when it leaves or the archive locks. Without a picture the
 * place holds a sign, so nothing jumps.
 */
export function PersonPicture({ mark, pictures, size }: { mark: TimelineMark; pictures: PersonPictures; size: keyof typeof PLACE }) {
  const { t } = useTranslation();
  const box = useRef<HTMLSpanElement>(null);
  const onScreen = useOnScreen(box, "0px", false);
  // A better picture may come while the Event lasts: its score or its end changes then.
  const version = `${mark.id} ${mark.person?.confidence} ${mark.ongoing} ${pictures.epoch}`;
  const picture = usePicture(pictures.shelf, version, (signal) => pictures.load(mark.id, signal), onScreen && !pictures.locked, pictures.token);
  const state = pictures.locked ? "locked" : picture.state;
  const tile = size === "tile";
  const failed = state === "failed" && t("archive.events.pictureFailed");
  return (
    <>
      <span ref={box} className={`flex-none ${PLACE[size]} rounded overflow-hidden flex flex-col items-center justify-center gap-2 muted`} style={{ background: "var(--sunken)" }} data-testid="person-picture" data-state={state}>
        {picture.state === "shown" ? <img src={picture.url} alt={t("archive.events.picture", { time: clock(new Date(mark.at)) })} className="w-full h-full object-scale-down" />
          : state === "locked" ? <LockIcon /> : <PersonIcon size={tile ? 48 : 24} />}
        {tile && failed && <span className="px-2 text-center text-xs" title={failed}>{failed}</span>}
      </span>
      {!tile && failed && <span className="order-last basis-full muted">{failed}</span>}
    </>
  );
}

/** A lock in place of what the locked archive holds back. */
export function LockIcon() {
  return <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" aria-hidden="true"><rect x="5" y="11" width="14" height="9" rx="2" /><path d="M8 11V7a4 4 0 0 1 8 0v4" /></svg>;
}

/**
 * The hive's detector pauses after repeated failures (`analytics.degraded`).
 * The owner reads since when, why and what to do, on the hive page and on a
 * camera's; anybody else, on the camera page, only that it pauses, which
 * explains missing badges. Not tied to the Capability: a detector that never
 * started is not declared.
 */
export function DetectionPaused({ hive, client, cameraId, owner }: { hive: Hive; client: HiveClient | null; cameraId?: string; owner: boolean }) {
  const { t, i18n } = useTranslation();
  const pause = useDetectionPause(hive, client, cameraId);
  if (!pause) return null;
  const time = new Date(pause.since).toLocaleString(i18n.language, { dateStyle: "short", timeStyle: "short" });
  return (
    <div role="status" className="card callout text-sm space-y-1" data-testid="detection-paused">
      <p className={owner ? "font-medium" : undefined}>{t("detection.paused", { time })}</p>
      {owner && <p>{t(`detection.reason.${pause.reason}`, { defaultValue: t("detection.reason.unknown") })} <span className="muted">{t("detection.goesOn")}</span></p>}
    </div>
  );
}
