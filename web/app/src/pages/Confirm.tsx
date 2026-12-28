import { useEffect, useRef, useState, type FormEvent } from "react";
import { useNavigate, useSearch } from "@tanstack/react-router";
import { useTranslation } from "react-i18next";
import { CamhiveError, unwrap } from "@camhive/api";
import { api } from "@/lib/api";
import { errorMessage } from "@/lib/errors";
import { Field } from "@/components/Field";
import { AuthHeader } from "@/components/AuthHeader";

/** Pause after a code was asked for: every new code voids the one before, and the cloud's rate limit asks for a minute as well. */
const RESEND_PAUSE_MS = 60_000;

export function Confirm() {
  const { t } = useTranslation();
  const nav = useNavigate();
  const search = useSearch({ from: "/confirm" });
  const emailField = useRef<HTMLInputElement>(null);
  const [email, setEmail] = useState(search.email ?? "");
  const [code, setCode] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [resend, setResend] = useState<"ready" | "sending" | "paused">("ready");
  const [resentTo, setResentTo] = useState<string | null>(null);

  useEffect(() => {
    if (resend !== "paused") return;
    const id = setTimeout(() => setResend("ready"), RESEND_PAUSE_MS);
    return () => clearTimeout(id);
  }, [resend]);

  async function submit(e: FormEvent) {
    e.preventDefault();
    setError(null);
    try {
      unwrap(await api.POST("/v1/auth/confirm", { body: { email, code } }));
      await nav({ to: "/login", search: { confirmed: "1" } });
    } catch (err) {
      setError(errorMessage(t, err));
    }
  }
  async function sendAgain() {
    // The page may not know the address (opened without ?email=): the browser then asks for it.
    if (!emailField.current?.reportValidity()) return;
    setResend("sending");
    setError(null);
    setResentTo(null);
    try {
      unwrap(await api.POST("/v1/auth/resend", { body: { email } }));
      setResentTo(email);
      setResend("paused");
    } catch (err) {
      setError(errorMessage(t, err));
      setResend(err instanceof CamhiveError && err.code === "rate_limited" ? "paused" : "ready");
    }
  }
  return (
    <form className="card sm:!p-8 mt-4" onSubmit={(e) => void submit(e)} aria-label={t("auth.confirm")}>
      <AuthHeader title={t("auth.confirm")} intro={search.email ? t("auth.registerDone", { email: search.email }) : undefined} />
      <Field ref={emailField} label={t("auth.email")} name="email" type="email" required value={email} onChange={(e) => setEmail(e.target.value)} />
      <Field label={t("auth.code")} name="code" inputMode="numeric" pattern="[0-9]{6}" required value={code} onChange={(e) => setCode(e.target.value)} />
      {error && <p role="alert" className="error mb-3">{error}</p>}
      <button className="btn w-full">{t("auth.confirm")}</button>
      <div className="mt-5 text-sm">
        <button type="button" className="link" disabled={resend !== "ready"} onClick={() => void sendAgain()}>{t("auth.resendCode")}</button>
        <div role="status" className="muted mt-2">
          {resentTo && <p>{t("auth.resendDone", { email: resentTo })}</p>}
          {resend === "paused" && <p>{t("auth.resendPause")}</p>}
        </div>
      </div>
    </form>
  );
}
