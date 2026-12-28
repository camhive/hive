// Whether a hive records (#172, ADR-0024 amendment). The hive's recording
// watchdog says it in GET /v0/hive (not_recording) when the app reaches the
// hive; the cloud keeps the hive's last word (recording_stopped in the hive
// list) for when it cannot. The hive's own answer is fresher and wins.
import type { hiveComponents } from "@camhive/api";
import type { Hive } from "./hives";

export type NotRecording = hiveComponents["schemas"]["NotRecording"];
export type HiveInfoAnswer = { not_recording?: NotRecording; engine?: hiveComponents["schemas"]["EngineHangs"] };

/** engine: the video engine's process is there, and what is wrong with it (#290, #294). */
export type RecordingStop = { since: string; reason: string; source: "hive" | "cloud"; engine?: hiveComponents["schemas"]["EngineTrouble"] };

/** The stop to show: the hive's answer when there is one, else the cloud's; undefined while recording. */
export function recordingStop(hive: Hive, info: HiveInfoAnswer | undefined): RecordingStop | undefined {
  if (info) {
    const { not_recording: stop, engine } = info;
    return stop && { since: stop.since, reason: stop.reason, source: "hive", ...(engine?.silent_s ? { engine: engine.why ?? "no_answer" } : {}) };
  }
  const r = hive.recording_stopped;
  return r ? { since: r.since, reason: r.reason, source: "cloud" } : undefined;
}
