import { useTranslation } from "react-i18next";
import type { TFunction } from "i18next";
import { useMe } from "@/lib/session";
import { useHives } from "@/lib/hives";
import { errorMessage } from "@/lib/errors";
import { useAcknowledge, useMutes, useOutages, useUnmute, type Mute, type Outage } from "@/lib/notify";

/** The i18n key part of a kind: "camera.offline" → "camera_offline" (dots separate i18n keys). */
export const kindKey = (k: string) => k.replace(".", "_");

/** What an outage is: "Garage is offline", "Home stopped recording". */
export function outageWhat(t: TFunction, o: Outage): string {
  return t(`outage.what.${kindKey(o.kind)}`, { hive: o.hive_name, camera: o.camera_name || o.camera_id });
}

/** What a mute holds: "motion", "everything on Home", "everything on a camera of Home". */
export function muteScope(t: TFunction, m: Mute, hiveName: (id: string) => string): string {
  const what = m.kind ? t(`mute.what.${kindKey(m.kind)}`) : t("mute.what.all");
  if (!m.hive_id) return what;
  return t(m.camera_id ? "mute.onCamera" : "mute.on", { what, hive: hiveName(m.hive_id) });
}

function useHiveName() {
  const hives = useHives();
  return (id: string) => [...(hives.data?.hives ?? []), ...(hives.data?.shared ?? [])].find((h) => h.id === id)?.name ?? id;
}

/** Every active mute with its end and a way to end it now (#175): on every page, so a mute is never silent about itself. */
export function MuteBanner() {
  const me = useMe();
  if (!me.data) return null;
  return <MuteBannerFor />;
}

function MuteBannerFor() {
  const mutes = useMutes();
  if (!mutes.data?.length) return null;
  return (
    <div role="status" data-testid="mute-banner" className="px-4 py-2 text-sm text-center" style={{ background: "var(--accent-soft)", color: "var(--accent-text)", borderBottom: "1px solid var(--border)" }}>
      <MuteList mutes={mutes.data} />
    </div>
  );
}

/** The active mutes on the settings page. */
export function ActiveMutes() {
  const mutes = useMutes();
  if (!mutes.data?.length) return null;
  return <MuteList mutes={mutes.data} />;
}

function MuteList({ mutes }: { mutes: Mute[] }) {
  const { t, i18n } = useTranslation();
  const unmute = useUnmute();
  const hiveName = useHiveName();
  return (
    <ul className="space-y-1">
      {mutes.map((m) => (
        <li key={m.id} className="flex flex-wrap items-center justify-center gap-2">
          <span>{t("mute.banner", { time: new Date(m.until).toLocaleString(i18n.language, { dateStyle: "medium", timeStyle: "short" }), scope: muteScope(t, m, hiveName) })}</span>
          <button type="button" className="btn btn-secondary btn-sm" disabled={unmute.isPending} onClick={() => unmute.mutate(m.id)}>{t("mute.unmute")}</button>
        </li>
      ))}
      {unmute.isError && <li role="alert" className="error">{errorMessage(t, unmute.error)}</li>}
    </ul>
  );
}

/** One outage: what, since when, how many reminders, and "I know" while it is open and not acknowledged. */
export function OutageCard({ outage }: { outage: Outage }) {
  const { t, i18n } = useTranslation();
  const ack = useAcknowledge();
  const time = (s: string) => new Date(s).toLocaleString(i18n.language, { dateStyle: "medium", timeStyle: "short" });
  const acked = !!outage.acknowledged_at || ack.isSuccess;
  return (
    <div className="space-y-1" data-testid={`outage-${outage.id}`}>
      <p className="font-medium">{outageWhat(t, outage)}</p>
      <p className="muted">
        {outage.ended_at ? t("outage.ended", { since: time(outage.started_at), time: time(outage.ended_at) }) : t("outage.since", { time: time(outage.started_at) })}
        {outage.reminders > 0 && <> · {t("outage.reminders", { count: outage.reminders })}</>}
      </p>
      {!outage.ended_at && (acked
        ? <p role="status">{t("outage.acked")}</p>
        : <button type="button" className="btn btn-sm" disabled={ack.isPending} onClick={() => ack.mutate(outage.id)}>{t("outage.ack")}</button>)}
      {ack.isError && <p role="alert" className="error">{errorMessage(t, ack.error)}</p>}
    </div>
  );
}

/** The open outages of one hive on its page, each with "I know" (#175). */
export function HiveOutages({ hiveId }: { hiveId: string }) {
  const { t } = useTranslation();
  const outages = useOutages();
  const open = (outages.data ?? []).filter((o) => o.hive_id === hiveId);
  if (!open.length) return null;
  return (
    <section className="card text-sm space-y-3" aria-label={t("outage.title")} data-testid="hive-outages">
      <h2 className="font-semibold">{t("outage.title")}</h2>
      {open.map((o) => <OutageCard key={o.id} outage={o} />)}
    </section>
  );
}
