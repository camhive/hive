import { useTranslation } from "react-i18next";
import type { CameraHealth, HiveCamera, HiveClient } from "@camhive/api";
import type { Hive } from "@/lib/hives";
import { useHiveCapability } from "@/lib/capabilities";
import { useCameraCare } from "@/lib/hiveApi";
import { careFacts } from "@/lib/cameraCare";
import { isOffline, offlineSince } from "@/lib/cameraOffline";

/**
 * The health line on the camera page (#163): what the hive saw and what to
 * do. An offline camera has no health to judge: the line says since when it
 * is offline (#194), and nothing while the app does not know.
 */
export function CameraCareLine({ hive, client, camera, health }: { hive: Hive; client: HiveClient | null; camera: HiveCamera; health?: CameraHealth }) {
  const { t, i18n } = useTranslation();
  const cap = useHiveCapability(hive, "camera.care");
  const care = useCameraCare(hive, client, camera.id, cap.has).data;
  const when = (iso?: string) => (iso ? new Date(iso).toLocaleString(i18n.language, { dateStyle: "short", timeStyle: "short" }) : "");
  if (!cap.has || !care?.checked_at) return null;
  if (!care.degraded) {
    const offline = isOffline(camera, health) && when(offlineSince(health));
    const state = health?.online ? t("cameraCare.ok") : offline ? t("cameraCare.offlineSince", { time: offline }) : "";
    return state ? <p className="text-sm muted" data-testid="camera-care">{t("cameraCare.title")}: {state}</p> : null;
  }
  const since = when(care.since);
  return (
    <div role="status" className="callout text-sm space-y-1" data-testid="camera-care">
      <p className="font-medium">{t("cameraCare.title")}: {since ? t("cameraCare.degradedSince", { time: since }) : t("cameraCare.degraded")}</p>
      <ul className="list-disc pl-5 space-y-0.5">
        {careFacts(care, t).map((f) => <li key={f.reason}>{f.text} <span className="muted">{f.advice}</span></li>)}
      </ul>
    </div>
  );
}

/** The small badge in the camera list and on tiles: shown while the hive says the camera is degraded. */
export function CareBadge({ health, onTile }: { health?: CameraHealth; onTile?: boolean }) {
  const { t } = useTranslation();
  const care = health?.care;
  if (!care?.degraded) return null;
  const label = t("cameraCare.badge", { reasons: care.reasons.map((r) => t(`cameraCare.reason.${r}`)).join(", ") });
  return (
    <span className={onTile ? "inline-flex items-center gap-1 rounded px-1.5 py-0.5 bg-black/50 text-amber-300" : "badge badge-danger"} title={label} aria-label={label} data-testid="care-badge">
      <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2.4" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true"><path d="M12 3 2 21h20L12 3z" /><path d="M12 10v5M12 18h.01" /></svg>
      {!onTile && t("cameraCare.degraded")}
    </span>
  );
}
