import { useState, type FormEvent } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { useTranslation } from "react-i18next";
import { unwrap } from "@camhive/api";
import { api } from "@/lib/api";
import { useMe } from "@/lib/session";
import { formatLimit, SHOWN_LIMITS, useMyPlan, usePlans, type Entitlements } from "@/lib/plan";
import { supportUrl } from "@/lib/support";
import { errorMessage } from "@/lib/errors";
import { Field } from "@/components/Field";

/** The account's plan and limits, promo codes and, in a build with a support link, what Supporter raises (#55, ADR-0028). */
export function Plan() {
  const { t } = useTranslation();
  const me = useMe();
  const mine = useMyPlan();
  const support = supportUrl();
  if (me.isPending) return <p className="muted">…</p>;
  if (!me.data) return <p className="card">{t("errors.unauthenticated")}</p>;
  return (
    <div className="space-y-6 max-w-none">
      <h1 className="page-title">{t("plan.title")}</h1>
      {mine.data && (
        <section className="card" aria-label={t("plan.current")}>
          <p className="text-lg"><span className="muted">{t("plan.current")}:</span> <strong data-testid="current-plan">{mine.data.plan.name}</strong></p>
          {mine.data.addons.length > 0 && <p className="text-sm muted mt-1">{t("plan.addons")}: {mine.data.addons.map((a) => `${a.name ?? a.id} × ${a.quantity ?? 1}`).join(", ")}</p>}
          {mine.data.promos.length > 0 && <p className="text-sm muted mt-1">{t("plan.promos")}: {mine.data.promos.join(", ")}</p>}
          <div data-testid="my-limits"><Limits plan="mine" entitlements={mine.data.entitlements} /></div>
          <p className="text-xs muted mt-3">{t("plan.neverLimited")}</p>
        </section>
      )}
      {support && <Supporter url={support} />}
      <PromoCard />
    </div>
  );
}

function Supporter({ url }: { url: string }) {
  const { t } = useTranslation();
  const tiers = usePlans();
  if (!tiers.data) return null;
  return (
    <section aria-label={t("plan.compare")}>
      <h2 className="text-lg font-semibold mb-1">{t("plan.compare")}</h2>
      <p className="text-sm muted mb-3">{t("plan.supporter")} <a className="link" href={url} target="_blank" rel="noopener noreferrer">{t("plan.supportLink")}</a></p>
      <ul className="grid grid-cols-1 gap-4 md:grid-cols-2" data-testid="tiers">
        {tiers.data.map((p) => (
          <li key={p.id} className="card" data-testid={`tier-${p.id}`}>
            <h3 className="text-lg font-semibold">{p.name}</h3>
            <Limits plan={p.id} entitlements={p.entitlements} />
          </li>
        ))}
      </ul>
    </section>
  );
}

function Limits({ plan, entitlements }: { plan: string; entitlements: Entitlements }) {
  const { t } = useTranslation();
  return (
    <dl className="kv text-sm mt-4">
      {SHOWN_LIMITS.map((key) => (
        <div key={key} className="py-2 border-t" style={{ borderColor: "var(--border)" }}>
          <dt className="muted">{t(`plan.keys.${key}`)}</dt>
          <dd data-key={key} data-plan={plan}>{formatLimit(entitlements[key], t)}</dd>
        </div>
      ))}
    </dl>
  );
}

function PromoCard() {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const [code, setCode] = useState("");
  const [msg, setMsg] = useState<{ ok?: string; err?: string }>({});
  async function submit(e: FormEvent) {
    e.preventDefault();
    setMsg({});
    try {
      unwrap(await api.POST("/v1/me/promo", { body: { code: code.trim() } }));
      await qc.invalidateQueries({ queryKey: ["me", "plan"] });
      setCode("");
      setMsg({ ok: t("plan.promoRedeemed") });
    } catch (err) {
      setMsg({ err: errorMessage(t, err) });
    }
  }
  return (
    <form className="card" onSubmit={(e) => void submit(e)} aria-label={t("plan.promo")}>
      <h2 className="text-lg font-semibold mb-1">{t("plan.promo")}</h2>
      <p className="muted text-sm mb-3">{t("plan.promoHelp")}</p>
      <Field label={t("plan.promoCode")} name="promo" required autoComplete="off" value={code} onChange={(e) => setCode(e.target.value)} />
      {msg.err && <p role="alert" className="error mb-3">{msg.err}</p>}
      {msg.ok && <p role="status" className="muted mb-3">{msg.ok}</p>}
      <button className="btn">{t("plan.redeem")}</button>
    </form>
  );
}
