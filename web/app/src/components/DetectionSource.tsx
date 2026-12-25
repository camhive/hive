import { useTranslation } from "react-i18next";
import type { HiveClient } from "@camhive/api";
import { useCameraCare } from "@/lib/hiveApi";
import { sourceFacts } from "@/lib/detectionSource";
import type { Hive } from "@/lib/hives";
import { usePersonDetection } from "@/lib/persons";

/**
 * What person detection looks at on a camera whose video does not serve it
 * (ADR-0025, decision 2): the camera's snapshots, or nothing, with the reasons
 * and what to set. A camera whose video serves gets no line.
 */
export function DetectionSourceLine({ hive, client, cameraId, owner }: { hive: Hive; client: HiveClient | null; cameraId: string; owner: boolean }) {
  const { t, i18n } = useTranslation();
  const shown = usePersonDetection(hive, owner);
  const source = useCameraCare(hive, client, cameraId, shown).data?.detection;
  if (!shown || !source || source.source === "keyframes") return null;
  const off = source.source === "none";
  return (
    <div role={off ? "status" : undefined} className={off ? "callout text-sm space-y-1" : "text-sm muted"} data-testid="detection-source">
      <p className={off ? "font-medium" : undefined}>{t(off ? "detectionSource.off" : "detectionSource.snapshots")}</p>
      <ul className="list-disc pl-5 space-y-0.5">
        {sourceFacts(source, t, i18n.language).map((f) => <li key={f.text}>{f.text} <span className="muted">{f.advice}</span></li>)}
      </ul>
    </div>
  );
}
