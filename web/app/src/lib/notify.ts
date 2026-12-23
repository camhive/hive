// Notification preferences (ADR-0021): one document per account; settings
// per kind, reminders of outages, acknowledgements and mutes (#175).
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { unwrap, type components } from "@camhive/api";
import { api } from "./api";

export type NotifySettings = components["schemas"]["NotificationSettings"];
export type CameraNotify = NotifySettings["cameras"][number];
export type NotifyKind = keyof NotifySettings["kinds"];
export type KindSetting = components["schemas"]["NotifyKind"];
export type Repeat = KindSetting["repeat"];
export type NotifyChannel = "email" | "push";
export type NotifyMode = NotifySettings["motion_mode"];
export type Outage = components["schemas"]["Outage"];
export type Mute = components["schemas"]["Mute"];

/** The kinds in the order the settings page shows them: outages first. */
export const KINDS: NotifyKind[] = ["hive.offline", "camera.offline", "recording.stopped", "storage.low", "disk.failing", "camera.degraded", "motion"];
/** Kinds that remind while they last (#175); the rest notify once per episode. */
export const OUTAGES: NotifyKind[] = ["hive.offline", "camera.offline", "recording.stopped", "storage.low"];
export const REPEATS: Repeat[] = ["once", "escalating", "30m", "1h", "6h", "daily"];
/** When motion notifies (#157), in the order the select shows them. */
export const MODES: NotifyMode[] = ["immediate", "hourly", "daily", "quiet"];
export const COOLDOWNS = [1, 5, 10, 15, 30, 60] as const;
const KEY = ["me", "notifications"];
const MUTES = ["me", "mutes"];
const OUTAGES_KEY = ["me", "outages"];

export const isOutage = (k: string): boolean => (OUTAGES as string[]).includes(k);

export function useNotifySettings() {
  return useQuery({ queryKey: KEY, queryFn: async () => unwrap(await api.GET("/v1/me/notifications")) });
}

/** Saves the whole document; the server's answer becomes the cached copy. */
export function useSaveNotifySettings() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: async (s: NotifySettings) => unwrap(await api.PUT("/v1/me/notifications", { body: toSave(s) })),
    onSuccess: (saved) => qc.setQueryData(KEY, saved),
  });
}

/** The document as it is saved: without the read-only parts and the deprecated
 * events of apps before #175 (the cloud would map them over kinds), with the browser's zone. */
export function toSave(s: NotifySettings): NotifySettings {
  const { channels: _, counts: __, events: ___, ...rest } = s;
  return { ...rest, time_zone: localZone() }; // times in mails and quiet hours follow this browser
}

/** The document with one kind's setting changed. */
export function withKind(s: NotifySettings, kind: NotifyKind, patch: Partial<KindSetting>): NotifySettings {
  return { ...s, kinds: { ...s.kinds, [kind]: { ...s.kinds[kind], ...patch } } };
}

/** A camera's motion setting; motion on every 10 minutes when it has none. */
export function cameraPrefs(s: NotifySettings, hive: string, camera: string): CameraNotify {
  return s.cameras.find((c) => c.hive_id === hive && c.camera_id === camera) ?? { hive_id: hive, camera_id: camera, motion: true, cooldown_minutes: 10 };
}

/** The document with one camera's setting replaced or added. */
export function withCamera(s: NotifySettings, c: CameraNotify): NotifySettings {
  const rest = s.cameras.filter((x) => x.hive_id !== c.hive_id || x.camera_id !== c.camera_id);
  const at = s.cameras.findIndex((x) => x.hive_id === c.hive_id && x.camera_id === c.camera_id);
  const cameras = at < 0 ? [...rest, c] : [...rest.slice(0, at), c, ...rest.slice(at)];
  return { ...s, cameras };
}

/** The browser's IANA time zone, saved with every change. */
export function localZone(): string {
  return Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";
}

// Mutes (#175).

export type MuteLength = "1h" | "8h" | "tomorrow" | "custom";
export const MUTE_LENGTHS: MuteLength[] = ["1h", "8h", "tomorrow", "custom"];
/** The longest mute the cloud accepts. */
export const MAX_MUTE_DAYS = 14;

/**
 * When a mute chosen now ends: in one or eight hours, tomorrow at 08:00 in
 * the browser's zone, or the custom time (a datetime-local value).
 */
export function muteUntil(length: MuteLength, now: Date, custom = ""): Date {
  switch (length) {
    case "1h": return new Date(now.getTime() + 3_600_000);
    case "8h": return new Date(now.getTime() + 8 * 3_600_000);
    case "tomorrow": return new Date(now.getFullYear(), now.getMonth(), now.getDate() + 1, 8, 0, 0, 0);
    case "custom": return new Date(custom);
  }
}

export type MuteScope = { kind?: NotifyKind; hive_id?: string; camera_id?: string };

/** The active mutes, refreshed every minute so one that ended disappears. */
export function useMutes() {
  return useQuery({ queryKey: MUTES, queryFn: async () => unwrap(await api.GET("/v1/me/mutes")).mutes, refetchInterval: 60_000 });
}

export function useMute() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: async ({ until, ...scope }: MuteScope & { until: Date }) =>
      unwrap(await api.POST("/v1/me/mutes", { body: { ...scope, until: until.toISOString() } })),
    onSuccess: () => qc.invalidateQueries({ queryKey: MUTES }),
  });
}

export function useUnmute() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: async (id: string) => unwrap(await api.DELETE("/v1/me/mutes/{id}", { params: { path: { id } } })),
    onSuccess: () => qc.invalidateQueries({ queryKey: MUTES }),
  });
}

/** Whether one of the mutes holds notifications of a hive (and camera), any kind. */
export function mutedFor(mutes: Mute[] | undefined, hive: string, camera?: string): Mute[] {
  return (mutes ?? []).filter((m) => (!m.hive_id || m.hive_id === hive) && (!m.camera_id || m.camera_id === camera));
}

// Outages (#175).

/** The open outages, refreshed every minute. */
export function useOutages() {
  return useQuery({ queryKey: OUTAGES_KEY, queryFn: async () => unwrap(await api.GET("/v1/me/outages")).outages, refetchInterval: 60_000 });
}

export function useOutage(id: string) {
  return useQuery({ queryKey: [...OUTAGES_KEY, id], queryFn: async () => unwrap(await api.GET("/v1/me/outages/{id}", { params: { path: { id } } })) });
}

export function useAcknowledge() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: async (id: string) => unwrap(await api.POST("/v1/me/outages/{id}/ack", { params: { path: { id } } })),
    onSuccess: (o) => {
      qc.setQueryData([...OUTAGES_KEY, o.id], o);
      return qc.invalidateQueries({ queryKey: OUTAGES_KEY, exact: true });
    },
  });
}
