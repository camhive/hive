import { useEffect, useMemo, useRef, useState, type FormEvent } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { useTranslation } from "react-i18next";
import { CamhiveError, unwrapHive, type AccessGrant, type CameraHealth, type HiveCamera, type HiveClient } from "@camhive/api";
import type { Hive } from "@/lib/hives";
import { transport } from "@/lib/transport";
import { errorMessage } from "@/lib/errors";
import { streamFor } from "@/lib/reconnect";
import type { PeerFactory, Signalling } from "@/lib/live";
import { activityRuns, coverage, dayKey, dayStart, exportCapMinutes, nextRecorded, recordedAt, snapshotName, timelineMarks, useCalendar, useEvents, useExports, useTimeline, withPersons, type ExportJob, type StreamName, type TimelineMark } from "@/lib/archive";
import { momentOf } from "@/lib/eventRows";
import { DayStrip } from "@/components/DayStrip";
import { DeleteRecordings } from "@/components/DeleteRecordings";
import { ArchivePlayer, DEFAULT_WINDOW_S, isTooMuchVideo, type PlayerDeps } from "@/lib/archivePlayer";
import { ArchiveSound } from "@/lib/archiveSound";
import { LiveTile } from "@/components/LiveTile";
import { PtzPad } from "@/components/PtzPad";
import { Timeline } from "@/components/Timeline";
import { EventList } from "@/components/EventList";
import { PersonStrip } from "@/components/PersonStrip";
import { CameraAlerts } from "@/components/CameraAlerts";
import { CameraCareLine } from "@/components/CameraCare";
import { useCloudReachable } from "@/lib/cloud";
import { Field } from "@/components/Field";
import { CameraEditForm, ReplaceButton, useCameraActions } from "@/components/CameraManage";
import { useHiveCapability } from "@/lib/capabilities";
import { encryptionKey, useArchiveEncryption } from "@/lib/archiveEncryption";
import { ArchiveLockNotice, focusLockNotice } from "@/components/ArchiveEncryption";
import { DetectionPaused, type PersonPictures } from "@/components/PersonEvent";
import { LoginInClear } from "@/components/LoginInClear";
import { DetectionSourceLine } from "@/components/DetectionSource";
import { fetchPicture, usePersonDetection, type PictureShelf } from "@/lib/persons";
import { saveBlob } from "@/lib/download";

export type CameraDetailProps = {
  hive: Hive;
  grant: AccessGrant;
  /** Live quality for this viewer: the plan's when remote, full at home. */
  quality?: "sub" | "full";
  client: HiveClient | null;
  camera: HiveCamera;
  health?: CameraHealth;
  signal: Signalling;
  /** The day on the timeline; a past day opens the recording instead of live video. */
  day: string;
  /** Opened for its recordings (#84): starts at the timeline, not live. */
  recordings?: boolean;
  onDay: (day: string) => void;
  onClose: () => void;
  paused?: boolean;
  peer?: PeerFactory;
  playerDeps?: PlayerDeps;
};

/**
 * The opened camera: live by default, with the day's recordings on a timeline
 * underneath. Seeking on the timeline plays the recording from there;
 * "Back to live" returns. Owners edit, switch off and remove the camera here.
 */
export function CameraDetail({ hive, grant, quality, client, camera, health, signal, day, recordings, onDay, onClose, paused, peer, playerDeps }: CameraDetailProps) {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const today = dayKey(new Date());
  const [mode, setMode] = useState<"live" | "archive">(day === today && !recordings ? "live" : "archive");
  const [stream, setStream] = useState<StreamName>("main");
  const calendar = useCalendar(client, camera.id, stream);
  const timeline = useTimeline(client, camera.id, stream, day);
  const events = useEvents(client, camera.id, day);
  const ranges = useMemo(() => coverage(timeline.data ?? [], dayStart(day)), [timeline.data, day]);
  const activity = useMemo(() => activityRuns(timeline.data ?? [], dayStart(day)), [timeline.data, day]);
  const persons = usePersonDetection(hive, grant.role === "owner");
  const marks = useMemo(() => {
    const all = timelineMarks(events.data ?? []);
    return persons ? withPersons(all, events.data ?? []) : all;
  }, [events.data, persons]);
  const [position, setPosition] = useState<Date | null>(null);
  const [picked, setPicked] = useState<number | undefined>(undefined); // the person the recording was last played from
  const [playError, setPlayError] = useState<string | null>(null);
  const [exporting, setExporting] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const [deletions, setDeletions] = useState(0); // pictures go with the footage deleted here
  const [alerts, setAlerts] = useState(false);
  const cloud = useCloudReachable();
  const video = useRef<HTMLVideoElement>(null);
  const player = useRef<ArchivePlayer | null>(null);
  const audioEl = useRef<HTMLAudioElement>(null);
  const sound = useRef<ArchiveSound | null>(null);
  const playing = useRef<{ at: Date; seconds: number } | null>(null); // the window the player shows
  const [soundOn, setSoundOn] = useState(false);
  const [rate, setRate] = useState(1);
  const owner = grant.role === "owner";
  const operator = owner || grant.role === "operator";
  const canDelete = useHiveCapability(hive, "archive.delete"); // minor entry point: hidden on an old hive (ADR-0022)
  const actions = useCameraActions(camera, client, onClose);
  const locked = useArchiveEncryption(hive, client).data?.state === "locked"; // ADR-0019: no playback, sound or export until unlocked
  // A 423 can be newer than the state last read (a restart): ask again, and the notice with the unlock appears.
  const relock = () => void qc.invalidateQueries({ queryKey: encryptionKey(hive.id) });
  useEffect(() => { if (locked) setExporting(false); }, [locked]);
  const shelf = useState<PictureShelf>(() => new Map())[0];
  const pictures: PersonPictures | undefined = persons ? {
    shelf,
    load: async (event, signal) => {
      const answer = await fetchPicture(hive, grant.token, camera.id, event, signal);
      if (answer.state === "locked") relock();
      return answer;
    },
    token: grant.token,
    epoch: deletions,
    locked,
    onUnlock: owner ? () => focusLockNotice(hive) : undefined,
  } : undefined;

  useEffect(() => () => { player.current?.stop(); sound.current?.stop(); }, []);
  // Opened, the page goes to the timeline and what begins right below it (scroll-mb; live on a phone as
  // much as leaves the player whole, which takes 32rem). Once: the other stream has a calendar of its
  // own, and nothing may move the page under the viewer later.
  const timelineBox = useRef<HTMLDivElement>(null);
  const placed = useRef(false);
  useEffect(() => {
    if (!calendar.data || placed.current) return;
    placed.current = true;
    timelineBox.current?.scrollIntoView?.({ block: "nearest" });
  }, [calendar.data]);
  // Another camera or day: start from a clean player.
  useEffect(() => {
    player.current?.stop();
    sound.current?.stop();
    playing.current = null;
    setPosition(null);
    setPicked(undefined);
    setPlayError(null);
    setExporting(false);
    setDeleting(false);
  }, [camera.id, day]);

  /** Plays from an event: a row of the list, a picture, a person's sign on the timeline. */
  const pick = (m: TimelineMark) => void seek(momentOf(m), m.person && m.id);

  async function seek(want: Date, person?: number) {
    setMode("archive");
    setPicked(person);
    const at = nextRecorded(ranges, want);
    if (!at) {
      setPosition(want);
      setPlayError(t("archive.noFootageHere"));
      return;
    }
    setPosition(at);
    setPlayError(null);
    playing.current = null; // until the new window plays, the video's time is not this window's
    if (!video.current) return;
    player.current ??= new ArchivePlayer(video.current, (path, sig) => transport.fetch(hive, path, { token: grant.token, signal: sig }),
      { onError: (err) => setPlayError(t(isTooMuchVideo(err) ? "archive.keyframesFarApart" : "archive.playbackFailed")), ...playerDeps });
    const range = recordedAt(ranges, at);
    const duration = Math.min(DEFAULT_WINDOW_S, Math.max(1, Math.floor(((range?.[1] ?? at.getTime() + DEFAULT_WINDOW_S * 1000) - at.getTime()) / 1000)));
    try {
      await player.current.play(camera.id, stream, at, duration, { main: camera.streams?.main?.Codec, sub: camera.streams?.sub?.Codec });
      playing.current = { at, seconds: duration };
      if (soundOn) void startSound();
    } catch (err) {
      showFailure(err, t("archive.playbackFailed"));
    }
  }

  // A locked archive has its notice with the unlock; the answer may be newer than the state last read.
  function showFailure(err: unknown, fallback: string) {
    if (err instanceof CamhiveError && err.code === "archive_locked") {
      relock();
      return;
    }
    setPlayError(err instanceof CamhiveError ? errorMessage(t, err) : fallback);
  }

  // Sound is fetched only while the viewer wants it (ADR-0015).
  async function startSound() {
    const w = playing.current;
    if (!w || !audioEl.current || !video.current) return;
    sound.current ??= new ArchiveSound(audioEl.current, video.current, (path, sig) => transport.fetch(hive, path, { token: grant.token, signal: sig }));
    try {
      await sound.current.start(camera.id, stream, w.at, w.seconds);
    } catch (err) {
      setSoundOn(false);
      showFailure(err, errorMessage(t, err));
    }
  }

  function toggleSound() {
    const on = !soundOn;
    setSoundOn(on);
    if (on) void startSound();
    else sound.current?.stop();
  }

  /** The moment the video shows now. */
  function shownAt(): Date | null {
    const w = playing.current;
    return w && video.current ? new Date(w.at.getTime() + video.current.currentTime * 1000) : null;
  }

  // The playhead follows playback.
  function onTimeUpdate() {
    const at = shownAt();
    if (at) setPosition(at);
  }

  // A window ends: play on from where it stopped, over a gap if there is one, within the day.
  function onEnded() {
    const w = playing.current;
    if (!w) return;
    const next = nextRecorded(ranges, new Date(w.at.getTime() + w.seconds * 1000));
    if (next && dayKey(next) === day) void seek(next);
  }

  function changeRate(r: number) {
    setRate(r);
    if (video.current) {
      video.current.defaultPlaybackRate = r; // survives the next window's load
      video.current.playbackRate = r;
    }
  }

  // Saves the frame on screen as PNG; it never leaves the browser.
  function snapshot() {
    const v = video.current;
    const at = shownAt() ?? position;
    if (!v?.videoWidth || !at) return;
    const canvas = document.createElement("canvas");
    canvas.width = v.videoWidth;
    canvas.height = v.videoHeight;
    canvas.getContext("2d")?.drawImage(v, 0, 0, v.videoWidth, v.videoHeight);
    canvas.toBlob((blob) => { if (blob) saveBlob(blob, snapshotName(camera.name, at)); }, "image/png");
  }

  function backToLive() {
    player.current?.stop();
    sound.current?.stop();
    playing.current = null;
    setPosition(null);
    setPicked(undefined);
    setPlayError(null);
    setExporting(false);
    setMode("live");
    onDay(today); // also drops view=recordings, so a reload or a shared link opens live
  }

  function pickDay(d: string) {
    if (d !== today) setMode("archive");
    onDay(d);
  }

  const live = mode === "live";
  const days = calendar.data ?? [];
  return (
    <section className="space-y-3" aria-label={camera.name} data-testid="camera-detail">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h2 className="text-lg font-semibold truncate">{camera.name}{camera.group && <span className="muted font-normal text-sm"> · {camera.group}</span>}</h2>
        <div className="flex flex-wrap items-center gap-1">
          {owner && client && (
            <>
              <button type="button" className="btn btn-ghost btn-sm" aria-expanded={actions.editing} onClick={() => actions.setEditing((v) => !v)}>{t("cameras.editCamera")}</button>
              {cloud && <button type="button" className="btn btn-ghost btn-sm" aria-expanded={alerts} onClick={() => setAlerts((v) => !v)}>{t("notify.cameraButton")}</button>}
              <button type="button" className="btn btn-ghost btn-sm" onClick={() => void actions.patch({ enabled: !camera.enabled })}>{camera.enabled ? t("cameras.turnOff") : t("cameras.turnOn")}</button>
              <button type="button" className="btn btn-ghost btn-sm !text-[var(--danger)]" onClick={() => void actions.remove()}>{t("cameras.remove")}</button>
            </>
          )}
          <button type="button" className="btn btn-ghost btn-sm" aria-label={t("live.close")} onClick={onClose}>
            <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" aria-hidden="true"><path d="M6 6l12 12M18 6 6 18" /></svg>
          </button>
        </div>
      </div>
      {actions.error && <p role="alert" className="error text-sm">{actions.error}</p>}
      {actions.mismatch && <ReplaceButton onReplace={actions.replace} />}
      {actions.editing && <div className="card"><CameraEditForm hive={hive} camera={camera} onSubmit={actions.patch} /></div>}
      {alerts && owner && cloud && <div className="card"><CameraAlerts hive={hive} cameraId={camera.id} /></div>}
      <CameraCareLine hive={hive} client={client} camera={camera} health={health} />
      <LoginInClear health={health} owner={owner} />
      <DetectionPaused hive={hive} client={client} cameraId={camera.id} owner={owner} />
      <DetectionSourceLine hive={hive} client={client} cameraId={camera.id} owner={owner} />

      {live && (
        <LiveTile hiveId={hive.id} camera={camera} health={health} stream={streamFor(quality, "detail")} signal={signal} iceServers={grant.ice_servers} paused={paused} peer={peer} owner={owner}>
          {operator && client && <PtzPad client={client} cameraId={camera.id} />}
        </LiveTile>
      )}
      {/* #126: the player, then its own controls; nothing lies over the video. */}
      <div className={live ? "hidden" : "space-y-2"}>
        <div className="bg-black rounded-lg aspect-video overflow-hidden">
          <video ref={video} className="w-full h-full object-contain" controls playsInline data-testid="player" onTimeUpdate={onTimeUpdate} onEnded={onEnded}
            onError={(e) => { if (e.currentTarget.getAttribute("src")) setPlayError(t("archive.playbackFailed")); }} />
          <audio ref={audioEl} hidden />
        </div>
        <div className="flex flex-wrap items-center gap-2 text-sm" data-testid="player-controls">
          <button type="button" className="btn btn-secondary btn-sm" aria-pressed={soundOn} disabled={locked} onClick={toggleSound}>{soundOn ? t("archive.soundOn") : t("archive.soundOff")}</button>
          <label className="muted" htmlFor="speed">{t("archive.speed")}</label>
          <select id="speed" className="input input-sm !w-auto" value={rate} onChange={(e) => changeRate(Number(e.target.value))}>
            {[1, 2, 4, 8].map((r) => <option key={r} value={r}>{r}×</option>)}
          </select>
          <button type="button" className="btn btn-secondary btn-sm" onClick={snapshot} disabled={!position}>{t("archive.snapshot")}</button>
          {position && <span className="ml-auto tabular-nums font-medium" data-testid="position">{position.toLocaleString()}</span>}
        </div>
      </div>

      {/* The one place for notices: the locked archive, a playback failure, the hint before a moment is picked. */}
      <div className="space-y-2 empty:hidden" data-testid="notices">
        <ArchiveLockNotice hive={hive} client={client} owner={owner} onUnlocked={() => { if (!live && position) void seek(position); }} />
        {playError && <p role="alert" className="callout error text-sm">{playError}</p>}
        {!live && !position && !playError && !locked && <p className="callout muted text-sm">{t("archive.pickMoment")}</p>}
      </div>

      <div ref={timelineBox} className={`scroll-mb-20 ${live && pictures && !locked ? "max-sm:scroll-mb-[clamp(5rem,calc(100dvh-32rem),15rem)]" : ""}`}>
        <Timeline day={day} ranges={ranges} events={marks} position={live ? (day === today ? new Date() : null) : position} onSeek={(at) => void seek(at)} activity={activity} focus={recordings} persons={pictures && { pictures, onPick: pick }} />
      </div>
      {pictures && <PersonStrip key={day} marks={marks} pictures={pictures} current={picked} onPick={pick} />}
      {calendar.data && (days.length === 0 ? <p className="muted text-sm">{t("archive.noFootage")}</p> : <DayStrip footage={days} day={day} today={today} onPick={pickDay} />)}

      {/* The actions on what is shown, in one row; the stream applies to the timeline, playback and exports. */}
      <div className="flex flex-wrap items-center gap-2 text-sm" data-testid="archive-actions">
        {!live && <button type="button" className="btn btn-sm" onClick={backToLive}><span className="dot" style={{ color: "var(--accent)" }} aria-hidden="true" />{t("live.backToLive")}</button>}
        {operator && client && <button type="button" className="btn btn-secondary btn-sm" onClick={() => setExporting((v) => !v)} disabled={!position || locked}>{t("archive.exportFromHere")}</button>}
        {owner && client && canDelete.has && <button type="button" className="btn btn-ghost btn-sm" aria-expanded={deleting} onClick={() => setDeleting((v) => !v)}>{t("deletion.thisDay")}</button>}
        <span className="ml-auto flex items-center gap-2">
          <label className="muted" htmlFor="stream">{t("archive.stream")}</label>
          <select id="stream" className="input input-sm !w-auto" value={stream} onChange={(e) => setStream(e.target.value as StreamName)}>
            <option value="main">main</option>
            <option value="sub">sub</option>
          </select>
        </span>
      </div>
      {/* After the actions: opened, the event list would push them far below the timeline. */}
      <EventList marks={marks} onPick={pick} pictures={pictures} />

      {deleting && owner && client && (
        <div className="card" role="region" aria-label={t("deletion.title")}>
          <DeleteRecordings client={client} cameras={[camera]} hiveName={hive.name ?? hive.id} preset={{ camera: camera.id, from: dayStart(day), to: nextDay(day) }}
            onDone={() => { setDeletions((n) => n + 1); player.current?.stop(); sound.current?.stop(); playing.current = null; setPosition(null); }} />
        </div>
      )}
      {operator && client && (
        <div aria-label={t("archive.export")} role="region">
          {exporting && position && (
            <ExportForm capMinutes={exportCapMinutes(grant.export_max_minutes)} start={position} onSubmit={async (minutes) => {
              unwrapHive(await client.POST("/v0/cameras/{id}/exports", { params: { path: { id: camera.id } }, body: { start: position.toISOString(), duration_seconds: minutes * 60, stream } }));
              setExporting(false);
              await qc.invalidateQueries({ queryKey: ["exports"] });
            }} />
          )}
          <ExportList client={client} hive={hive} token={grant.token} locked={locked} onLocked={relock} />
        </div>
      )}
    </section>
  );
}

function ExportForm({ capMinutes, start, onSubmit }: { capMinutes: number; start: Date; onSubmit: (minutes: number) => Promise<void> }) {
  const { t } = useTranslation();
  const [minutes, setMinutes] = useState(Math.min(10, capMinutes));
  const [error, setError] = useState<string | null>(null);
  async function submit(e: FormEvent) {
    e.preventDefault();
    setError(null);
    try {
      await onSubmit(minutes);
    } catch (err) {
      setError(err instanceof CamhiveError && err.code === "plan_limit" ? t("archive.exportLimit", { count: capMinutes }) : errorMessage(t, err));
    }
  }
  return (
    <form className="card mt-1 flex flex-wrap items-end gap-3" onSubmit={(e) => void submit(e)} aria-label={t("archive.exportForm")}>
      <p className="text-sm muted w-full">{t("archive.exportStart", { at: start.toLocaleString() })}</p>
      <div className="w-40"><Field label={t("archive.exportMinutes")} name="minutes" type="number" min={1} max={capMinutes} required value={minutes} onChange={(e) => setMinutes(Number(e.target.value))} hint={t("archive.exportCap", { count: capMinutes })} /></div>
      <button className="btn mb-4">{t("archive.startExport")}</button>
      {error && <p role="alert" className="error text-sm w-full">{error}</p>}
    </form>
  );
}

function ExportList({ client, hive, token, locked, onLocked }: { client: HiveClient; hive: Hive; token: string; locked: boolean; onLocked: () => void }) {
  const { t } = useTranslation();
  const jobs = useExports(client);
  async function download(j: ExportJob) {
    const res = await transport.fetch(hive, `/v0/exports/${encodeURIComponent(j.id ?? "")}/file`, { token });
    if (res.ok) saveBlob(await res.blob(), j.file_name ?? "export.mp4");
    else if (res.status === 423) onLocked();
  }
  if (!jobs.data?.length) return null;
  return (
    <div className="mt-2">
      <h3 className="eyebrow mb-1">{t("archive.exports")}</h3>
      <ul className="text-sm divide-y divide-[var(--border)]" aria-label={t("archive.exports")}>
        {jobs.data.map((j) => (
          <li key={j.id} className="list-row py-2" data-testid="export" data-status={j.status}>
            <span>{j.start ? new Date(j.start).toLocaleString() : ""} · {Math.round((j.duration_seconds ?? 0) / 60)} min · {j.stream}</span>
            <span className="flex items-center gap-2">
              <span className="muted">{t(`archive.status.${j.status ?? "running"}`)}{j.error ? `: ${j.error}` : ""}</span>
              {j.status === "done" && <button type="button" className="link" disabled={locked} onClick={() => void download(j)}>{t("archive.download")}</button>}
            </span>
          </li>
        ))}
      </ul>
    </div>
  );
}

/** Local midnight after a `YYYY-MM-DD` day. */
function nextDay(day: string): Date {
  const d = dayStart(day);
  d.setDate(d.getDate() + 1);
  return d;
}
