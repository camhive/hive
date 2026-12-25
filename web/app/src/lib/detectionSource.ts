// Why person detection does not use a camera's video, or nothing of the
// camera at all (ADR-0025, decision 2), each with what the owner can do.
import type { TFunction } from "i18next";
import type { DetectionSource } from "@camhive/api";

export interface SourceFact { text: string; advice: string }

export function sourceFacts(s: DetectionSource, t: TFunction, language: string): SourceFact[] {
  const facts: SourceFact[] = [];
  if (s.keyframes) {
    const seconds = s.keyframe_interval_s?.toLocaleString(language, { maximumFractionDigits: 0 });
    facts.push({
      text: s.keyframes === "keyframes_sparse" && seconds ? t("detectionSource.keyframes.keyframes_every", { seconds }) : t(`detectionSource.keyframes.${s.keyframes}`),
      advice: t(s.keyframes === "codec" ? "detectionSource.advice.codec" : "detectionSource.advice.interval"),
    });
  }
  if (s.snapshot) facts.push({ text: t(`detectionSource.snapshot.${s.snapshot}`), advice: t(`detectionSource.snapshotAdvice.${s.snapshot}`) });
  return facts;
}
