import { useEffect, useRef } from "react";
import { Link, useParams, useSearch } from "@tanstack/react-router";
import { useTranslation } from "react-i18next";
import { useMe } from "@/lib/session";
import { errorMessage } from "@/lib/errors";
import { useAcknowledge, useOutage } from "@/lib/notify";
import { OutageCard } from "@/components/Outages";

/**
 * The page an outage's notification links to (#175): what it is and since
 * when, with "I know". Opened from the push action or the e-mail link
 * (`?ack=1`) it acknowledges at once; the person already said so there.
 */
export function OutagePage() {
  const { t } = useTranslation();
  const { id } = useParams({ from: "/outages/$id" });
  const { ack } = useSearch({ from: "/outages/$id" });
  const me = useMe();
  if (me.isPending) return <p className="muted">…</p>;
  if (!me.data) {
    const next = `/outages/${encodeURIComponent(id)}${ack ? "?ack=1" : ""}`;
    return <p className="card">{t("outage.signIn")} <Link to="/login" search={{ next }} className="underline">{t("nav.signIn")}</Link></p>;
  }
  return <OutageView id={id} ack={!!ack} />;
}

function OutageView({ id, ack }: { id: string; ack: boolean }) {
  const { t } = useTranslation();
  const outage = useOutage(id);
  const acknowledge = useAcknowledge();
  const asked = useRef(false);
  const o = outage.data;
  useEffect(() => {
    if (!ack || !o || o.ended_at || o.acknowledged_at || asked.current) return;
    asked.current = true;
    acknowledge.mutate(o.id);
  }, [ack, o, acknowledge]);

  if (outage.isPending) return <p className="muted">…</p>;
  if (!o) return <p role="alert" className="card error">{errorMessage(t, outage.error)}</p>;
  return (
    <div className="space-y-4">
      <h1 className="page-title">{t("outage.title")}</h1>
      <section className="card text-sm">
        <OutageCard outage={o} />
        {acknowledge.isError && <p role="alert" className="error">{errorMessage(t, acknowledge.error)}</p>}
      </section>
      <p className="text-sm">
        <Link to="/hives/$id" params={{ id: o.hive_id }} search={o.camera_id ? { camera: o.camera_id } : {}} className="underline">{t("outage.open")}</Link>
        {" · "}
        <Link to="/notifications" className="underline">{t("notify.title")}</Link>
      </p>
    </div>
  );
}
