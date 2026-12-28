import { describe, expect, it } from "vitest";
import { activityRuns, type Segment } from "../src/lib/archive";
import { stillBefore, waveHeights, WINDOW } from "../src/lib/activityWave";
import { cameraDay, day, h, type Scene } from "./activity-days";

/** The steps of a scene's day: when, how high the wave stands, and whether something moved. */
const steps = (name: Scene) => {
  const { segments, moving, at } = cameraDay(name);
  return activityRuns(segments, day).video.flat().map((p, k) => ({ v: p.v, moving: moving[k]!, at: at[k]! }));
};
type Step = ReturnType<typeof steps>[number];
/** The height that `share` of the steps stay at or below. */
const height = (of: Step[], share: number) => of.map((s) => s.v).sort((a, b) => a - b)[Math.floor(share * (of.length - 1))]!;
const still = (name: Scene) => steps(name).filter((s) => !s.moving);
const moving = (name: Scene) => steps(name).filter((s) => s.moving);
const within = (of: Step[], from: number, to: number) => of.filter((s) => s.at >= from && s.at < to);
/** Minutes of still picture in one piece that the wave draws in its upper half. */
const falseBlock = (of: Step[]) => {
  let [run, longest] = [0, 0];
  for (const s of of) {
    run = !s.moving && s.v > 0.5 ? run + 1 : 0;
    longest = Math.max(longest, run);
  }
  return longest / 6;
};

describe("the activity wave's height (#266)", { timeout: 20_000 }, () => {
  it.each(["empty", "emptySteady", "night125", "night200", "night300", "fading", "patchy", "windy", "morning", "evening", "keys4empty", "keys12empty", "keys15empty", "keys18empty", "keys20empty", "keys25empty", "keys30empty", "keys45empty", "keys60empty"] as const)(
    "%s: a day on which nothing happened stays a low band", (name) => {
      expect(height(steps(name), 0.5)).toBeLessThan(0.05);
      expect(height(steps(name), 0.95)).toBeLessThan(0.3);
      expect(height(steps(name), 0.99)).toBeLessThan(0.5);
      expect(falseBlock(steps(name))).toBeLessThan(1);
    });

  it.each([
    ["steady", 0.8], ["spike", 0.8], ["variable", 0.55], ["hour", 0.5], ["halfDay", 0.5], ["night125visits", 0.5], ["night200visits", 0.5], ["garden", 0.9],
    ["keys4", 0.55], ["keys20", 0.8], ["keys30", 0.8], ["keys60", 0.8], ["keys30night", 0.8],
  ] as const)("%s: the still picture lies at the bottom and movement stands out", (name, middle) => {
    expect(height(still(name), 0.5)).toBeLessThan(0.05);
    expect(height(still(name), 0.95)).toBeLessThan(0.2);
    expect(height(moving(name), 0.5)).toBeGreaterThan(middle);
    expect(height(moving(name), 0.95)).toBeGreaterThan(0.75);
  });

  it.each(["street", "party"] as const)("%s: movement that hardly pauses for hours still stands above the night", (name) => {
    expect(height(within(steps(name), 0, h(4)), 0.95)).toBeLessThan(0.1);
    expect(height(moving(name), 0.5)).toBeGreaterThan(0.4);
    expect(height(moving(name), 0.9)).toBeGreaterThan(0.7);
  });

  it("hardly takes a day's light for movement", () => {
    expect(height(steps("daylight"), 0.5)).toBeLessThan(0.05);
    expect(height(steps("daylight"), 0.99)).toBeLessThan(0.6);
    expect(falseBlock(steps("daylight"))).toBeLessThan(5);
  });

  it.each(["mow60", "mow90"] as const)("%s: draws movement without a pause from its first minute to its last", (name) => {
    const of = moving(name);
    expect(height(of.slice(0, 72), 0.5)).toBeGreaterThan(0.75);
    expect(height(of.slice(-72), 0.5)).toBeGreaterThan(0.75);
    expect(height(of, 0.1)).toBeGreaterThan(0.6);
  });

  // The accepted limits: ADR-0015 says the same in words.
  it("takes what moves without a pause for hours for the still picture, and draws only what changes in it", () => {
    for (const name of ["mow180", "traffic"] as const) {
      expect(height(moving(name), 0.5)).toBeGreaterThan(0.05);
      expect(height(moving(name), 0.5)).toBeLessThan(0.6);
    }
  });

  it.each(["sunNoon", "sunMorning"] as const)("%s: takes light that comes and goes within a few hours for movement, for less than an hour", (name) => {
    expect(height(steps(name), 0.5)).toBeLessThan(0.05);
    expect(falseBlock(steps(name))).toBeGreaterThan(20);
    expect(steps(name).filter((s) => s.v > 0.5).length / 6).toBeLessThan(60);
  });

  it("highway: a road that is busy night and day has lulls as its still picture", () => {
    expect(height(still("highway"), 0.99)).toBeLessThan(0.05);
    expect(height(moving("highway"), 0.5)).toBeGreaterThan(0.3);
    expect(height(moving("highway"), 0.9)).toBeGreaterThan(0.7);
    expect(height(moving("highway"), 0.1)).toBeLessThan(0.05);
  });

  it("faint: movement of 4 % is told from noise in the middle, not in its weakest steps", () => {
    expect(height(moving("faint"), 0.5)).toBeGreaterThan(height(still("faint"), 0.95) + 0.1);
    expect(height(moving("faint"), 0.1)).toBeLessThan(height(still("faint"), 0.95));
  });

  it("shows a visit once recording has been back for half an hour, whatever was before the gap", () => {
    expect(height(within(moving("gap"), h(14, 30), h(14, 40)), 0.1)).toBeGreaterThan(0.6);
  });

  it("sees movement that fills three quarters of every hour for all of its length", () => {
    expect(height(moving("works"), 0.1)).toBeGreaterThan(0.5);
    expect(height(within(still("works"), h(9), h(16)), 0.9)).toBeLessThan(0.1);
  });

  it("draws about one step in a hundred at the top, so that much movement differs from little", () => {
    const top = steps("variable").filter((s) => s.v === 1).length / steps("variable").length;
    expect(top).toBeGreaterThan(0.007);
    expect(top).toBeLessThan(0.013);
    expect(height(moving("variable"), 0.1)).toBeLessThan(0.45);
  });

  it("shows a passer-by of twenty seconds between keyframes half a minute apart", () => {
    expect(Math.max(...moving("keys30glimpse").map((s) => s.v))).toBeGreaterThan(0.7);
    expect(height(still("keys30glimpse"), 0.99)).toBeLessThan(0.3);
  });

  it("draws a single spike at the top and leaves the rest of the day as it was", () => {
    const [with_, without] = [steps("spike"), steps("steady")];
    const top = with_.filter((s) => s.at > h(3, 10) && s.at < h(3, 30) && s.v === 1);
    expect(top).toHaveLength(1);
    expect(height(with_, 0.5)).toBeCloseTo(height(without, 0.5), 2);
    expect(height(moving("spike"), 0.5)).toBeCloseTo(height(moving("steady"), 0.5), 1);
  });

  describe("today, whose last steps have only a past", () => {
    describe("fetched every minute", () => {
      const { at, segments } = cameraDay("later");
      const kbps = segments.flatMap((s) => s.activity!.video_kbps);
      const drawn = (until: number) => waveHeights(kbps.slice(0, at.filter((s) => s < until).length));
      /** The most that one fetch in (from, to] changes a step of [first, last) that was older than twenty minutes at the fetch before. */
      const redrawn = ([from, to]: [number, number], [first, last]: [number, number]) => {
        let before = drawn(from);
        let most = 0;
        for (let until = from + 60; until <= to; until += 60) {
          const now = drawn(until);
          before.forEach((v, k) => {
            if (at[k]! >= first && at[k]! < Math.min(last, until - 60 - 1200)) most = Math.max(most, Math.abs(now[k]! - v));
          });
          before = now;
        }
        return most;
      };
      const visit: [number, number] = [h(15, 30), h(15, 33)];

      it("does not redraw an earlier visit because of the switch to infrared, and noise only a little", () => {
        expect(redrawn([h(15, 54), h(19)], visit)).toBeLessThan(0.01);
        expect(redrawn([h(16), h(19)], [0, h(17)])).toBeLessThan(0.15);
      });

      // An accepted limit, see ADR-0015: an hour of movement gets its height, and its place in the scale, when it is over.
      it("redraws an earlier visit only once a long movement is over, and leaves it in sight", () => {
        expect(redrawn([h(19), h(20)], visit)).toBeLessThan(0.05);
        expect(redrawn([h(20), h(20, 30)], visit)).toBeLessThan(0.9);
        expect(height(within(steps("later"), ...visit), 0.5)).toBeGreaterThan(0.1);
      });
    });

    /** Three minutes of a little movement, and two of much that begin or end twenty minutes ago. */
    const littleThenMuch = (count: number, much: "begins" | "ends") => {
      const from = count - 120 - (much === "ends" ? 12 : 0);
      const kbps = Array.from({ length: count }, (_, k) => 700 + (k % 3) + (k >= 60 && k < 78 ? 500 : k >= from && k < from + 12 ? 3000 : 0));
      return waveHeights(kbps)[70];
    };

    it.each([360, 540, 1080])("makes the scale from the steps older than twenty minutes (%i steps of footage)", (count) => {
      expect(littleThenMuch(count, "begins")).toBeGreaterThan(0.95);
      expect(littleThenMuch(count, "ends")).toBeLessThan(0.3);
    });

    it("makes the scale from every step of less than an hour of footage", () => {
      expect(littleThenMuch(359, "begins")).toBeLessThan(0.3);
    });

    it("tells much from little when recording began a quarter of an hour ago", () => {
      const kbps = Array.from({ length: 90 }, (_, k) => 700 + (k % 3) + (k >= 30 && k < 36 ? 2100 : k >= 60 && k < 66 ? 500 : 0));
      const heights = waveHeights(kbps);
      expect(heights[32]).toBeGreaterThan(0.95);
      expect(heights[62]).toBeLessThan(0.35);
      expect(heights[62]).toBeGreaterThan(0.15);
    });

    it("shows somebody who has been there for a quarter of an hour", () => {
      expect(height(moving("now"), 0.1)).toBeGreaterThan(0.5);
    });

    it.each(["empty", "keys4empty", "keys15empty", "keys30empty", "keys60empty"] as const)("%s: stays low when an hour has only just begun", (name) => {
      const kbps = cameraDay(name).segments.flatMap((s) => s.activity!.video_kbps);
      for (let hour = 1; hour < 24; hour++) {
        const heights = waveHeights(kbps.slice(0, hour * 360 + (hour % 5) + 1));
        expect(heights.filter((v) => v > 0.5).length / heights.length).toBeLessThan(0.01);
      }
    });

    it("takes the switch to infrared for movement for its first quarter of an hour, then never again", () => {
      expect(height(within(steps("dusk"), h(17), h(17, 10)), 0.1)).toBeGreaterThan(0.5); // ten minutes after it
      expect(height(within(steps("evening"), h(17), h(17, 20)), 0.95)).toBeLessThan(0.3); // twenty minutes after it
    });
  });

  it.each([0, 1])("keeps the level of a sliding window, step by step (falling by %i a step)", (fall) => {
    let seed = 1;
    const kbps = Array.from({ length: WINDOW * 2 + 50 }, (_, k) => ((seed = (seed * 48_271) % 2_147_483_647) % 900) + 2000 - fall * k);
    const plain = kbps.map((_, k) => {
      const window = kbps.slice(Math.max(0, k + 1 - WINDOW), Math.max(k + 1, 120)).sort((a, b) => a - b);
      return window[Math.floor(0.2 * window.length)];
    });
    expect(stillBefore(kbps)).toEqual(plain);
  });

  it("takes the scale from this day alone, also when a segment runs over midnight", () => {
    const before = { start: new Date(day.getTime() - 590_000).toISOString(), duration_ms: 600_000, activity: { step_s: 10, video_kbps: [...new Array<number>(59).fill(90_000), 690] } };
    const [first, ...rest] = activityRuns([before, ...cameraDay("hour").segments], day).video;
    expect(first).toHaveLength(1);
    expect(rest.flat().map((p) => p.v)).toEqual(steps("hour").map((s) => expect.closeTo(s.v, 1)));
  });

  it("keeps a camera that sends nothing for part of the day, or at all, on the scale", () => {
    const heights = (video_kbps: number[]) => activityRuns([{ start: day.toISOString(), duration_ms: video_kbps.length * 10_000, activity: { step_s: 10, video_kbps } } satisfies Segment], day).video.flat().map((p) => p.v);
    expect(heights([0, 0, 0])).toEqual([0, 0, 0]);
    expect(heights([700])).toEqual([0]);
    expect(heights([0, 0, 0, 0, 0, 0, 1000, 1000, 0])).toEqual([0, 0, 0, 0, 0, 0, 1, 1, 0]);
    // An encoder that hardly wanders: one per cent more is not movement.
    expect(Math.max(...heights(Array.from({ length: 600 }, (_, k) => (k % 20 === 0 ? 1010 : 1000))))).toBeLessThan(0.2);
  });
});
