import { useState, type KeyboardEvent } from "react";

const STEPS: Record<string, number> = { ArrowRight: 1, ArrowLeft: -1, Home: -Infinity, End: Infinity };

/**
 * One Tab stop for a row of buttons that can be long (a toolbar): the arrow
 * keys, Home and End move inside it, and Tab comes back to where one was.
 */
export function useRoving(ids: number[]) {
  const [at, setAt] = useState<number | undefined>(undefined);
  const stop = at !== undefined && ids.includes(at) ? at : ids[0];
  return {
    /** The button that Tab leads to from now on. */
    moveTo: setAt,
    button: (id: number) => ({ tabIndex: id === stop ? 0 : -1, onFocus: () => setAt(id) }),
    onKeyDown: (e: KeyboardEvent<HTMLElement>) => {
      const step = STEPS[e.key];
      if (step === undefined) return;
      e.preventDefault(); // the row does not scroll on its own as well
      const all = [...e.currentTarget.querySelectorAll("button")];
      const to = all.findIndex((b) => b === document.activeElement) + step;
      all[Math.min(Math.max(to, 0), all.length - 1)]?.focus();
    },
  };
}
