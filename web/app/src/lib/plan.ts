// Plans and entitlements for the account pages (#55).
import { useQuery } from "@tanstack/react-query";
import { unwrap, type components } from "@camhive/api";
import { api } from "./api";

export type PlanTier = components["schemas"]["PlanTier"];
export type Entitlements = components["schemas"]["Entitlements"];

export function useMyPlan(enabled = true) {
  return useQuery({ queryKey: ["me", "plan"], queryFn: async () => unwrap(await api.GET("/v1/me/plan")), enabled });
}

export function usePlans() {
  return useQuery({ queryKey: ["plans"], queryFn: async () => unwrap(await api.GET("/v1/plans")).plans, staleTime: 300_000 });
}

/**
 * The limits the cloud enforces today, in the order the plan page shows them.
 * The API sends more keys: what is not built (export.api,
 * updates.early_access), a count nothing checks yet (members.max), and what
 * is the same for everyone (ADR-0028).
 */
export const SHOWN_LIMITS = ["hives.max", "shares.max", "sessions.concurrent", "export.max_minutes", "notify.devices"] as const;

/** A limit for the reader: -1 is unlimited. */
export function formatLimit(v: unknown, t: (k: string) => string): string {
  if (typeof v !== "number") return "—";
  return v < 0 ? t("plan.unlimited") : String(v);
}
