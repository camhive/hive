import { useTranslation } from "react-i18next";
import type { CameraHealth } from "@camhive/api";

/** A camera that takes its login only unencrypted (ADR-0017, decision 10), for the owner, who can change that. */
export function LoginInClear({ health, owner }: { health?: CameraHealth; owner: boolean }) {
  const { t } = useTranslation();
  if (!owner || !Object.values(health?.streams ?? {}).some((s) => s.login_in_clear)) return null;
  return (
    <p className="callout text-sm" data-testid="login-in-clear">
      <span className="font-medium">{t("cameraOffline.inClear")}</span> {t("cameraOffline.inClearAdvice")}
    </p>
  );
}
