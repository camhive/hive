/** The support link of a build: undefined when unset, an error when it is no https address (vite.config.ts stops the build on it). */
export function checkSupportUrl(url: string | undefined): string | undefined {
  if (!url) return undefined;
  if (!URL.canParse(url) || new URL(url).protocol !== "https:") throw new Error(`VITE_SUPPORT_URL must be an https address, not ${url}`);
  return url;
}

/**
 * The payment page outside Camhive for supporters (ADR-0028), from
 * VITE_SUPPORT_URL at build time. Undefined when it is not set: there is then
 * no way to become a supporter, and the app does not present the plan.
 */
export const supportUrl = () => checkSupportUrl(import.meta.env.VITE_SUPPORT_URL as string | undefined);
