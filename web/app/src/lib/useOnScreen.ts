import { useEffect, useState } from "react";

/**
 * True while the element is (nearly) in the viewport; always true where
 * IntersectionObserver is missing. `before` is the answer until the observer
 * has spoken: false for what must not start for a whole list at once.
 */
export function useOnScreen(ref: React.RefObject<Element | null>, margin = "200px", before = true): boolean {
  const [on, setOn] = useState(before || typeof IntersectionObserver === "undefined");
  useEffect(() => {
    const el = ref.current;
    if (!el || typeof IntersectionObserver === "undefined") return;
    const io = new IntersectionObserver(([e]) => setOn(!!e?.isIntersecting), { rootMargin: margin });
    io.observe(el);
    return () => io.disconnect();
  }, [ref, margin]);
  return on;
}
