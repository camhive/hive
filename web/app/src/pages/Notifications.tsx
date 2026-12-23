import { useEffect, useState, type FormEvent } from "react";
import { useTranslation } from "react-i18next";
import { useMe } from "@/lib/session";
import { errorMessage } from "@/lib/errors";
import { useHives } from "@/lib/hives";
import { PushDevices } from "@/components/PushDevices";
import { ActiveMutes, kindKey } from "@/components/Outages";
import {
  isOutage, KINDS, localZone, MODES, MUTE_LENGTHS, muteUntil, REPEATS, useMute, useNotifySettings, useSaveNotifySettings, withKind,
  type MuteLength, type NotifyChannel, type NotifyKind, type NotifyMode, type NotifySettings, type Repeat,
} from "@/lib/notify";

/**
 * What reaches the account and how (ADR-0021): channels per kind, how
 * often outages remind (#175), when motion comes, quiet hours, the week's
 * counts (#157), and mutes for a period (#175).
 */
export function Notifications() {
  const { t } = useTranslation();
  const me = useMe();
  const settings = useNotifySettings();
  if (me.isPending || settings.isPending) return <p className="muted">…</p>;
  if (!me.data) return <p className="card">{t("errors.unauthenticated")}</p>;
  if (!settings.data) return <p role="alert" className="card error">{errorMessage(t, settings.error)}</p>;
  return (
    <div className="space-y-6">
      <div>
        <h1 className="page-title">{t("notify.title")}</h1>
        <p className="muted text-sm mt-1">{t("notify.intro", { email: me.data.email })}</p>
      </div>
      <PushDevices />
      <MuteForm />
      <SettingsForm initial={settings.data} />
    </div>
  );
}

function SettingsForm({ initial }: { initial: NotifySettings }) {
  const { t, i18n } = useTranslation();
  const save = useSaveNotifySettings();
  const [doc, setDoc] = useState(initial);
  const [saved, setSaved] = useState(false);
  useEffect(() => setSaved(false), [doc]);
  const channels = (initial.channels ?? []) as NotifyChannel[];
  const quiet = doc.quiet_hours ?? null;

  async function submit(e: FormEvent) {
    e.preventDefault();
    await save.mutateAsync(doc);
    setSaved(true);
  }
  const setQuiet = (q: NotifySettings["quiet_hours"]) => setDoc({ ...doc, quiet_hours: q });
  const counts = initial.counts;
  const number = (n: number) => n.toLocaleString(i18n.language);
  const label = (k: NotifyKind) => t(`notify.kinds.${kindKey(k)}`);

  return (
    <form className="space-y-6" onSubmit={(e) => void submit(e).catch(() => undefined)}>
      <section className="card" aria-label={t("notify.events")}>
        <h2 className="text-lg font-semibold mb-3">{t("notify.events")}</h2>
        {counts && <p className="text-sm mb-3">{t("notify.counts", { episodes: number(counts.episodes_week), pushes: number(counts.pushes_week) })}</p>}
        <table className="w-full text-sm">
          <thead>
            <tr>
              <th className="text-left py-2 muted font-normal">{t("notify.event")}</th>
              {channels.map((c) => <th key={c} className="text-left py-2 muted font-normal">{t(`notify.channel.${c}`)}</th>)}
              <th className="text-left py-2 muted font-normal">{t("notify.repeat")}</th>
            </tr>
          </thead>
          <tbody>
            {KINDS.map((k) => (
              <tr key={k} className="border-t align-top" style={{ borderColor: "var(--border)" }}>
                <td className="py-2 pr-2">{label(k)}<div className="muted text-xs">{t(`notify.kindHelp.${kindKey(k)}`)}</div></td>
                {channels.map((c) => (
                  <td key={c} className="py-2">
                    <input type="checkbox" aria-label={`${label(k)}: ${t(`notify.channel.${c}`)}`} checked={doc.kinds[k][c]}
                      onChange={(e) => setDoc(withKind(doc, k, { [c]: e.target.checked }))} />
                  </td>
                ))}
                <td className="py-2">
                  {isOutage(k) ? (
                    <select className="input input-sm !w-auto" aria-label={t("notify.repeatLabel", { kind: label(k) })} value={doc.kinds[k].repeat}
                      onChange={(e) => setDoc(withKind(doc, k, { repeat: e.target.value as Repeat }))}>
                      {REPEATS.map((r) => <option key={r} value={r}>{t(`notify.repeats.${r}`)}</option>)}
                    </select>
                  ) : k === "motion" ? (
                    <select className="input input-sm !w-auto" aria-label={t("notify.modeLabel", { group: label(k) })} value={doc.motion_mode}
                      onChange={(e) => setDoc({ ...doc, motion_mode: e.target.value as NotifyMode })}>
                      {MODES.map((m) => <option key={m} value={m}>{t(`notify.modes.${m}`)}</option>)}
                    </select>
                  ) : <span className="muted">{t("notify.repeats.once")}</span>}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
        <p className="muted text-xs mt-3">{t("notify.repeatHelp")}</p>
        <p className="muted text-xs mt-1">{t("notify.modesHelp")}</p>
        <p className="muted text-xs mt-1">{t("notify.perCamera")}</p>
      </section>

      <section className="card space-y-3" aria-label={t("notify.quiet")}>
        <label className="flex items-center gap-2 font-semibold">
          <input type="checkbox" checked={!!quiet} onChange={(e) => setQuiet(e.target.checked ? { start: "22:00", end: "07:00" } : null)} />
          {t("notify.quiet")}
        </label>
        <p className="muted text-sm">{t("notify.quietHelp")}</p>
        {quiet && (
          <div className="flex flex-wrap items-center gap-3 text-sm">
            <label htmlFor="quiet-start">{t("notify.from")}</label>
            <input id="quiet-start" type="time" className="input input-sm !w-auto" value={quiet.start} required onChange={(e) => setQuiet({ ...quiet, start: e.target.value })} />
            <label htmlFor="quiet-end">{t("notify.until")}</label>
            <input id="quiet-end" type="time" className="input input-sm !w-auto" value={quiet.end} required onChange={(e) => setQuiet({ ...quiet, end: e.target.value })} />
            <span className="muted">{localZone()}</span>
          </div>
        )}
      </section>

      {save.isError && <p role="alert" className="error">{errorMessage(t, save.error)}</p>}
      {saved && <p role="status" className="muted">{t("notify.saved")}</p>}
      <button className="btn" disabled={save.isPending}>{t("notify.save")}</button>
    </form>
  );
}

/** Mute for a period (#175): how long, what (a kind or everything) and where (a hive or all). */
function MuteForm() {
  const { t } = useTranslation();
  const hives = useHives();
  const mute = useMute();
  const [length, setLength] = useState<MuteLength>("1h");
  const [custom, setCustom] = useState("");
  const [kind, setKind] = useState<NotifyKind | "">("");
  const [hive, setHive] = useState("");
  const own = hives.data?.hives ?? []; // the account's own hives; shared ones are not theirs to mute

  async function submit(e: FormEvent) {
    e.preventDefault();
    await mute.mutateAsync({ until: muteUntil(length, new Date(), custom), ...(kind ? { kind } : {}), ...(hive ? { hive_id: hive } : {}) });
  }
  return (
    <section className="card space-y-3" aria-label={t("mute.title")}>
      <h2 className="text-lg font-semibold">{t("mute.title")}</h2>
      <p className="muted text-sm">{t("mute.help")}</p>
      <ActiveMutes />
      <form className="flex flex-wrap items-center gap-3 text-sm" onSubmit={(e) => void submit(e).catch(() => undefined)}>
        <label htmlFor="mute-length">{t("mute.length")}</label>
        <select id="mute-length" className="input input-sm !w-auto" value={length} onChange={(e) => setLength(e.target.value as MuteLength)}>
          {MUTE_LENGTHS.map((l) => <option key={l} value={l}>{t(`mute.lengths.${l}`)}</option>)}
        </select>
        {length === "custom" && (
          <input type="datetime-local" aria-label={t("mute.customLabel")} className="input input-sm !w-auto" value={custom} required onChange={(e) => setCustom(e.target.value)} />
        )}
        <label htmlFor="mute-kind">{t("mute.kind")}</label>
        <select id="mute-kind" className="input input-sm !w-auto" value={kind} onChange={(e) => setKind(e.target.value as NotifyKind | "")}>
          <option value="">{t("mute.allKinds")}</option>
          {KINDS.map((k) => <option key={k} value={k}>{t(`notify.kinds.${kindKey(k)}`)}</option>)}
        </select>
        {own.length > 0 && (
          <>
            <label htmlFor="mute-hive">{t("mute.hive")}</label>
            <select id="mute-hive" className="input input-sm !w-auto" value={hive} onChange={(e) => setHive(e.target.value)}>
              <option value="">{t("mute.allHives")}</option>
              {own.map((h) => <option key={h.id} value={h.id}>{h.name}</option>)}
            </select>
          </>
        )}
        <button className="btn btn-sm" disabled={mute.isPending}>{t("mute.button")}</button>
      </form>
      {mute.isError && <p role="alert" className="error text-sm">{errorMessage(t, mute.error)}</p>}
    </section>
  );
}
