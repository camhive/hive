// Who this browser profile is to the cloud when it asks for access to a hive
// (ADR-0004, amendment 2026-12-25): a random id that says nothing about the
// device or the person. A session belongs to it, so tabs and reloads share
// one.
const KEY = "camhive.client";

/** The id, made on first use; undefined where the browser keeps nothing, since each reload would be another client. */
export function clientID(): string | undefined {
  try {
    const kept = localStorage.getItem(KEY);
    if (kept && /^[0-9a-f]{32}$/.test(kept)) return kept;
    const id = Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) => b.toString(16).padStart(2, "0")).join("");
    localStorage.setItem(KEY, id);
    return id;
  } catch {
    return undefined;
  }
}
