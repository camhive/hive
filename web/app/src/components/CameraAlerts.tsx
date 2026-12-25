import { useTranslation } from "react-i18next";
import { errorMessage } from "@/lib/errors";
import { cameraPrefs, COOLDOWNS, muteUntil, mutedFor, useMute, useMutes, useNotifySettings, useSaveNotifySettings, withCamera, type CameraNotify } from "@/lib/notify";
import type { Hive } from "@/lib/hives";
import { usePersonDetection } from "@/lib/persons";

/** The owner's motion notifications for one camera (ADR-0021); saved on change. */
export function CameraAlerts({ hive, cameraId }: { hive: Hive; cameraId: string }) {
  const hiveId = hive.id;
  const { t } = useTranslation();
  const settings = useNotifySettings();
  const save = useSaveNotifySettings();
  const mutes = useMutes();
  const mute = useMute();
  const detects = usePersonDetection(hive, true);
  if (!settings.data) return settings.isError ? <p role="alert" className="error text-sm">{errorMessage(t, settings.error)}</p> : null;
  const doc = settings.data;
  const mine = cameraPrefs(doc, hiveId, cameraId);
  const change = (patch: Partial<CameraNotify>) => save.mutate(withCamera(doc, { ...mine, ...patch }));
  // A stored "persons only" stays in sight on a hive that no longer detects persons, to be seen and undone.
  const which = mine.persons_only ? (detects ? "personsOnlyHelp" : "personsUnavailable") : undefined;
  return (
    <div className="flex flex-wrap items-center gap-3 text-sm" role="group" aria-label={t("notify.cameraTitle")}>
      <label className="flex items-center gap-2">
        <input type="checkbox" checked={mine.motion} disabled={save.isPending} onChange={(e) => change({ motion: e.target.checked })} />
        {t("notify.cameraMotion")}
      </label>
      {(detects || which) && (
        <label className="flex items-center gap-2">
          <span className="muted">{t("notify.which")}</span>
          <select className="input input-sm !w-auto" value={which ? "persons" : "every"} disabled={save.isPending || !mine.motion}
            aria-describedby={which && `which-help-${cameraId}`}
            onChange={(e) => change({ persons_only: e.target.value === "persons" })}>
            <option value="every">{t("notify.everyMotion")}</option>
            <option value="persons">{t("notify.personsOnly")}</option>
          </select>
        </label>
      )}
      <label className="muted" htmlFor={`cooldown-${cameraId}`}>{t("notify.cooldown")}</label>
      <select id={`cooldown-${cameraId}`} className="input input-sm !w-auto" value={mine.cooldown_minutes} disabled={save.isPending || !mine.motion}
        onChange={(e) => change({ cooldown_minutes: Number(e.target.value) })}>
        {COOLDOWNS.map((m) => <option key={m} value={m}>{t("notify.minutes", { count: m })}</option>)}
      </select>
      {which && <span id={`which-help-${cameraId}`} className="muted">{t(`notify.${which}`)}</span>}
      {!doc.kinds.motion.email && !doc.kinds.motion.push && <span className="muted">{t("notify.motionOffEverywhere")}</span>}
      {mutedFor(mutes.data, hiveId, cameraId).length === 0 && ( // a mute that holds it shows in the banner with its end (#175)
        <button type="button" className="btn btn-secondary btn-sm" disabled={mute.isPending}
          onClick={() => mute.mutate({ hive_id: hiveId, camera_id: cameraId, until: muteUntil("8h", new Date()) })}>{t("mute.camera8h")}</button>
      )}
      {save.isError && <span role="alert" className="error">{errorMessage(t, save.error)}</span>}
      {mute.isError && <span role="alert" className="error">{errorMessage(t, mute.error)}</span>}
    </div>
  );
}
