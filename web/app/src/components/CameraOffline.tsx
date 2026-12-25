import { useTranslation } from "react-i18next";
import type { CameraHealth, HiveCamera } from "@camhive/api";
import { isOffline, offlineFacts } from "@/lib/cameraOffline";

/**
 * Why an offline camera has no picture and what to do (#194), in the player
 * and in the camera list; `brief` is the reason alone, for a tile of a grid.
 * Only the owner can edit the camera, so everyone else is sent to them.
 */
export function CameraOffline({ camera, health, owner = false, brief, className }: { camera: HiveCamera; health?: CameraHealth; owner?: boolean; brief?: boolean; className?: string }) {
  const { t, i18n } = useTranslation();
  if (!isOffline(camera, health)) return null;
  const { reason, notSearched } = offlineFacts(camera, health, owner, t);
  if (brief ? !reason : !reason && !notSearched) return null;
  const tried = reason && new Date(reason.lastAttempt).toLocaleTimeString(i18n.language, { hour: "2-digit", minute: "2-digit" });
  return (
    <div className={className} data-testid="camera-offline">
      {reason && <p><span className="font-medium">{reason.text}</span>{!brief && ` ${reason.advice}`}</p>}
      {!brief && notSearched && <p>{notSearched}</p>}
      {!brief && tried && <p className="opacity-70">{t("cameraOffline.lastAttempt", { time: tried })}</p>}
    </div>
  );
}
