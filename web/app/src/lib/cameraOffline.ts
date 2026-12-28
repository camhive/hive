// Why a camera is offline (#194): the hive's stable reason in the reader's
// language, with what to do. Reasons are per stream; a camera is offline
// when its main stream is.
import type { TFunction } from "i18next";
import type { CameraHealth, HiveCamera, NotConnected } from "@camhive/api";

type Reason = NotConnected["reason"];

/** The reasons the app has words for; a newer hive's others read as unknown. */
const REASONS: Record<Reason, true> = { unreachable: true, login_refused: true, login_downgrade: true, stream_missing: true, redirect: true, no_video: true, engine: true, unknown: true };

/** The hive's reason in the reader's language. */
export function reasonText(reason: string, t: TFunction): string {
  return t(`cameraOffline.reason.${known(reason)}`);
}

function known(reason: string): Reason {
  return Object.hasOwn(REASONS, reason) ? (reason as Reason) : "unknown";
}

/** Whether the hive says that an enabled camera is offline; false while the app does not know. */
export function isOffline(camera: HiveCamera, health: CameraHealth | undefined): boolean {
  return camera.enabled && !!health && !health.online;
}

/** Since when a camera is offline, as far back as the running hive saw. */
export function offlineSince(health: CameraHealth | undefined): string | undefined {
  return health?.streams?.main?.since;
}

/** What to say about an offline camera; a hive before v0.1.13 gives no reason. */
export interface OfflineFacts {
  reason?: { text: string; advice: string; lastAttempt: string };
  /**
   * The hive does not search for the camera where it is (ADR-0017 §7): for
   * the owner, who can enter a new address, unless the camera's address
   * answered or the hive itself is the trouble.
   */
  notSearched?: string;
}

export function offlineFacts(camera: HiveCamera, health: CameraHealth | undefined, owner: boolean, t: TFunction): OfflineFacts {
  const said = health?.streams?.main?.not_connected;
  const reason = said && known(said.reason);
  const routed = camera.network === "routed";
  const advice = !owner ? "not_owner" : reason === "unreachable" && routed ? "unreachable_routed" : reason;
  const mayHaveMoved = !reason || reason === "unreachable" || reason === "unknown";
  return {
    reason: said && { text: reasonText(said.reason, t), advice: t(`cameraOffline.advice.${advice}`), lastAttempt: said.last_attempt },
    notSearched: owner && routed && mayHaveMoved ? t("cameraOffline.notSearched") : undefined,
  };
}
