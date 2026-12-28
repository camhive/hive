// How high the activity wave stands (ADR-0015, #266). A still picture has a
// bit rate of its own, and that differs between cameras, between day and night
// and from step to step. The wave shows what lies above it. Heights are made
// from the day's steps around a moment, never from the visible window, so
// zooming and panning do not change them. The numbers were chosen on the days
// in test/activity-days.ts; a step is ten seconds.

/** An hour, in steps. */
const HOUR = 360;
/** How far before and after a moment its still picture is looked for. */
export const WINDOW = 2 * HOUR;
/** The first and last steps of the footage, which have next to nothing on one side and share the level there. */
const SHARED = HOUR / 3;

/** The value a `share` of the ascending `values` lies below; 0 without values. */
function quantile(values: ArrayLike<number>, share: number): number {
  return values[Math.min(values.length - 1, Math.floor(share * values.length))] ?? 0;
}

const ascending = (values: number[]) => Float64Array.from(values).sort();

/**
 * What a fifth of the steps lie below, of the two hours that end with each
 * step. The first twenty minutes have nothing before them and share theirs.
 * The window is kept in order from step to step, so a day costs milliseconds.
 */
export function stillBefore(kbps: number[]): number[] {
  const window = new Float64Array(WINDOW + 1); // its first `size` values ascend
  let size = 0;
  const placeOf = (x: number) => {
    let [low, high] = [0, size];
    while (low < high) {
      const middle = (low + high) >> 1;
      if (window[middle]! < x) low = middle + 1;
      else high = middle;
    }
    return low;
  };
  const level = kbps.map((x, k) => {
    const place = placeOf(x);
    window.copyWithin(place + 1, place, size++);
    window[place] = x;
    if (size > WINDOW) {
      const gone = placeOf(kbps[k - WINDOW]!);
      window.copyWithin(gone, gone + 1, size--);
    }
    return window[Math.floor(0.2 * size)]!;
  });
  const shared = Math.min(SHARED, kbps.length) - 1;
  return level.map((x, k) => (k < shared ? level[shared]! : x));
}

/**
 * The bit rate of the still picture at each step: what a fifth of the steps
 * lie below, in the two hours before or in the two hours after, whichever is
 * higher.
 *
 * - A low share, not the median: a street that is busy all day keeps its
 *   height, because its lulls set the level.
 * - Two windows side by side, not one around the moment: where the level jumps
 *   (infrared goes on or off), one of the two lies wholly on the right side of
 *   the jump, so a jump draws nothing on a finished day.
 * - Two hours, because movement without a pause is drawn whole as long as it
 *   fills up to 0.8 of the window: 96 minutes. Longer movement loses its
 *   beginning and its end, and beyond 192 minutes only what changes within it
 *   is left. A longer window would take daylight for movement: with three
 *   hours, a level that rises by half and falls again within eight hours is
 *   drawn in the upper half for 72 minutes, with two for 10. Light that comes
 *   and goes within three or four hours still looks like movement.
 * - The price: for 24 minutes (0.2 of the window) on the lower side of a jump,
 *   movement is lowered by the size of the jump.
 * - Today's last twenty minutes are provisional. A jump looks like movement
 *   for its first 16 minutes. Until something comes after it the two cannot be
 *   told apart, so movement that is still going on sinks as well after 16
 *   minutes without a pause, and comes back after it.
 */
function stillLevel(kbps: number[]): number[] {
  const before = stillBefore(kbps);
  const after = stillBefore([...kbps].reverse()).reverse();
  return before.map((x, k) => Math.max(x, after[k]!));
}

/**
 * How far single steps stray from both of their neighbours when nothing
 * happens: sensor noise, and the keyframe that one step has and the next has
 * not. `usual` is what nine in ten steps stay under, so that keyframes up to a
 * minute apart (in one step of six) are usual; `rare` is what 99 in 100 do.
 * Both are taken from the day's calm hours, because movement strays too. An
 * hour that has only begun says too little and does not count.
 */
function strayNoise(kbps: number[]): { usual: number; rare: number } {
  const strays = kbps.map((x, k) => {
    const [a, b] = [kbps[k - 1] ?? x, kbps[k + 1] ?? x];
    return Math.max(0, x - Math.max(a, b), Math.min(a, b) - x);
  });
  const hours: Float64Array[] = [];
  for (let k = 0; k === 0 || k + HOUR <= strays.length; k += HOUR) hours.push(ascending(strays.slice(k, k + HOUR)));
  const calm = (share: number) => quantile(ascending(hours.map((hour) => quantile(hour, share))), 0.1);
  return { usual: calm(0.9), rare: calm(0.99) };
}

/**
 * The wave's height, 0..1, at each of a day's steps: 0 up to the still level
 * and its noise, 1 at the day's busy level and above.
 *
 * - The busy level is what one step in a hundred lies above, a quarter of an
 *   hour of a whole day: a reconnect does not set the scale. Everything rarer
 *   is drawn at the top, however much more it is.
 * - It lies above the still level by at least six times what is left of the
 *   noise, and by at least a tenth of the day's highest still level (noise
 *   grows with the level). So a day on which nothing happened stays a low band.
 * - Today's provisional steps are drawn on this scale but do not make it, or
 *   infrared would redraw the whole day for a quarter of an hour. Of less than
 *   an hour of footage every step counts.
 */
export function waveHeights(kbps: number[]): number[] {
  const still = stillLevel(kbps);
  const { usual, rare } = strayNoise(kbps);
  const above = kbps.map((x, k) => Math.max(0, x - still[k]! - usual));
  const settled = above.length < HOUR ? above : above.slice(0, -SHARED);
  const busy = Math.max(1, quantile(ascending(settled), 0.99), 6 * (rare - usual), 0.1 * quantile(ascending(still), 0.99));
  return above.map((x) => Math.min(1, x / busy));
}
