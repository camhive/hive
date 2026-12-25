// Person detection in the app (ADR-0025 decisions 4 and 5): whether to show
// it, the picture of a person, and the detector's pause.
import { useEffect, useRef, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { unwrapHive, type HiveClient } from "@camhive/api";
import type { ArchiveEvent } from "./archive";
import { useHiveCapability } from "./capabilities";
import type { Hive } from "./hives";
import { useMyPlan } from "./plan";
import { transport } from "./transport";

/**
 * Whether badges, pictures and the filter are shown: the hive declares
 * analytics.objects and the owner's plan has more than motion. The app knows
 * the plan of the signed-in account only, so a member, and an owner without
 * the cloud, go by the hive's word.
 */
export function usePersonDetection(hive: Hive, owner: boolean): boolean {
  const { has } = useHiveCapability(hive, "analytics.objects");
  const level = useMyPlan(has && owner).data?.entitlements["analytics.level"];
  return has && !(owner && level === "motion");
}

/** What the hive said about a picture: here it is, the archive is locked, there is none, or no usable answer. */
export type PictureAnswer = { state: "ok"; picture: Blob } | { state: "locked" | "none" | "failed" };

/**
 * Fetches the picture of an Object event from the hive, on the path playback
 * takes, with the token in the header. No cache may keep it: "no-store" here
 * and from the hive, no React Query, and the service worker caches the app
 * shell only.
 */
export async function fetchPicture(hive: Hive, token: string, camera: string, event: number, signal: AbortSignal): Promise<PictureAnswer> {
  try {
    const res = await transport.fetch(hive, `/v0/cameras/${encodeURIComponent(camera)}/events/${event}/thumbnail`, { token, signal, cache: "no-store" });
    if (res.ok) return { state: "ok", picture: await res.blob() };
    if (res.status === 423) return { state: "locked" };
    return { state: res.status === 404 ? "none" : "failed" };
  } catch {
    return { state: "failed" };
  }
}

export type Picture = { state: "shown"; url: string } | { state: "loading" | "locked" | "none" | "failed" };

/**
 * One picture while `wanted`; as soon as it is not (off screen, archive
 * locked, page left) the request is cancelled and the blob released, so
 * nothing of it stays. `version` changes when the hive may have a better
 * picture; a new `token` tries again what failed.
 */
export function usePicture(load: (signal: AbortSignal) => Promise<PictureAnswer>, wanted: boolean, version: string, token: string): Picture {
  const [picture, setPicture] = useState<Picture>({ state: "loading" });
  const latest = useRef(load);
  latest.current = load;
  const [attempt, setAttempt] = useState(0);
  useEffect(() => { if (picture.state === "failed") setAttempt((n) => n + 1); }, [token]); // eslint-disable-line react-hooks/exhaustive-deps
  useEffect(() => {
    if (!wanted) return;
    const ctl = new AbortController();
    let url: string | undefined;
    void latest.current(ctl.signal).then((a) => {
      if (ctl.signal.aborted) return;
      if (a.state === "ok") setPicture({ state: "shown", url: (url = URL.createObjectURL(a.picture)) });
      else setPicture(a);
    });
    return () => {
      ctl.abort();
      if (url) URL.revokeObjectURL(url);
      setPicture({ state: "loading" });
    };
  }, [wanted, version, attempt]);
  return wanted ? picture : { state: "loading" };
}

/**
 * Why and since when the hive's detector pauses (`analytics.degraded`);
 * undefined while it does not. The hive's own Events come with those of any
 * camera, and a pause that goes on is in every window, so the last minute of
 * one camera answers for the hive.
 */
export function useDetectionPause(hive: Hive, client: HiveClient | null, cameraId: string | undefined): { since: string; reason: string } | undefined {
  const events = useQuery({
    queryKey: ["hive", hive.id, "detection-pause"],
    queryFn: async () => {
      const now = Date.now();
      const query = { from: new Date(now - 60_000).toISOString(), to: new Date(now).toISOString() };
      return unwrapHive(await client!.GET("/v0/cameras/{id}/events", { params: { path: { id: cameraId! }, query } })) as ArchiveEvent[];
    },
    enabled: !!client && !!cameraId,
    refetchInterval: 60_000,
    retry: false,
  });
  const e = events.data?.filter((x) => x.kind === "analytics.degraded" && !x.end).at(-1);
  return e && { since: e.at ?? "", reason: String((e.data as { reason?: unknown } | undefined)?.reason ?? "") };
}
