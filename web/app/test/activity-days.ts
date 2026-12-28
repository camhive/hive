// Whole days of activity profiles (ADR-0015) for the tests of the wave's
// scale. Each day is made frame by frame and cut the way a hive does it:
// segments end at the first keyframe after ten minutes, and each ten seconds
// of a segment have the bit rate of their frames (`videoKbps` in
// internal/archive/activity.go). Made up, not recorded: a main stream at 15
// frames a second. That movement makes P-frames up to five times larger is
// measured (ADR-0020); so is that a held bit rate rises by 4 to 23 % (camsim's
// scene encoded with x264).
import { dayStart, type Segment } from "../src/lib/archive";

export const day = dayStart("2026-11-09");
const FPS = 15;
const STEP_S = 10;
const SEGMENT_S = 600;

export const h = (hours: number, minutes = 0) => hours * 3600 + minutes * 60;

/** Comings and goings: `count` of them within [from, to), each lasting and enlarging the P-frames by something in the ranges. */
type Visits = { count: number; from: number; to: number; seconds: [number, number]; gain: [number, number] };

type Camera = {
  /** Bytes of a still scene's P-frame, and of a keyframe. */
  p?: number;
  i?: number;
  /** Seconds between keyframes. */
  gop?: number;
  /** How far the still scene wanders from one ten seconds to the next, as a fraction. */
  wander?: number;
  /** What the P-frames of the still scene are multiplied with at a second of the day: night, wind. */
  still?: (second: number) => number;
  visits?: Visits[];
  /** Seconds at which the connection breaks: the segment ends a moment after a keyframe. */
  breaks?: number[];
  /** Seconds of the day at which nothing is recorded, within `span`. */
  off?: (second: number) => boolean;
  /** The footage there is, in seconds of the day. */
  span?: [number, number];
};

/** A camera's day as the hive's timeline answers it, and which steps have movement in them. */
export type CameraDay = { segments: Segment[]; moving: boolean[]; /** second of the day */ at: number[] };

/** Repeatable numbers in 0..1 (mulberry32). */
function random(seed: number): () => number {
  let a = seed;
  return () => {
    a = (a + 0x6d2b79f5) | 0;
    let t = Math.imul(a ^ (a >>> 15), 1 | a);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

function film(seed: number, { p = 4000, i = 60_000, gop = 2, wander = 0.01, still = () => 1, visits = [], breaks = [], off = () => false, span = [0, h(24)] }: Camera): CameraDay {
  const next = random(seed);
  const between = ([a, b]: [number, number]) => a + (b - a) * next();
  const gain = new Float64Array(h(24)); // per second
  for (const v of visits) {
    for (let n = 0; n < v.count; n++) {
      const from = Math.floor(between([v.from, v.to]));
      const until = Math.min(from + Math.round(between(v.seconds)), h(24));
      const most = between(v.gain);
      for (let s = from; s < until; s++) gain[s] = Math.max(gain[s]!, most * between([0.6, 1]));
    }
  }
  const out: CameraDay = { segments: [], moving: [], at: [] };
  let bytes: number[] = [];
  let moved: boolean[] = [];
  let start = span[0];
  let scene = 1;
  const cut = (end: number) => {
    const length = end - start;
    const kbps = bytes.map((b, k) => Math.round((b * 8) / 1000 / Math.min(STEP_S, length - k * STEP_S)));
    out.segments.push({ start: new Date(day.getTime() + start * 1000).toISOString(), duration_ms: Math.round(length * 1000), activity: { step_s: STEP_S, video_kbps: kbps } });
    out.moving.push(...moved);
    out.at.push(...kbps.map((_, k) => start + k * STEP_S));
    [bytes, moved, start] = [[], [], end];
  };
  const frames = gop * FPS;
  const broken = new Set(breaks);
  for (let f = 0; f < (span[1] - span[0]) * FPS; f++) {
    const t = span[0] + f / FPS;
    const second = Math.floor(t);
    if (off(second)) {
      if (bytes.length > 0) cut(t);
      start = t + 1 / FPS;
      continue;
    }
    const key = f % frames === 0;
    if (key && t - start >= SEGMENT_S) cut(t);
    else if (f % FPS === 1 && broken.has(second)) cut(t);
    const k = Math.floor((t - start) / STEP_S);
    if (k === bytes.length) {
      bytes.push(0);
      moved.push(false);
      scene = 1 + wander * 1.7 * (next() + next() + next() - 1.5); // three uniform ones: about normal, sd `wander`
    }
    const noisy = 0.7 + 0.6 * next();
    bytes[k]! += key ? i * (0.95 + 0.1 * next()) * scene : p * still(second) * (1 + gain[second]!) * noisy * scene;
    if (gain[second]! > 0) moved[k] = true;
  }
  if (bytes.length > 0) cut(span[1]);
  return out;
}

const night = (s: number) => s < h(7) || s >= h(17);
const infrared = (times: number) => (s: number) => (night(s) ? times : 1);
const people = (count: number, from = h(6), to = h(23)): Visits => ({ count, from, to, seconds: [20, 240], gain: [1, 4] });
const wind = (s: number) => (s >= h(8) && s < h(18) ? 1.6 : 1);
const gusts = (s: number) => (s >= h(8) && s < h(18) ? 1.6 + 0.25 * Math.sin(s / 41) + 0.15 * Math.sin(s / 13) : 1);
/** Light that comes and goes between two times. At its height P-frames are 1.75 times as large, and the bit rate is 1.5 times as high. */
const light = (from: number, to: number) => (s: number) => (s > from && s < to ? 1 + 0.75 * Math.sin((Math.PI * (s - from)) / (to - from)) : 1);
/** Somebody comes close at `at` and stays for `seconds`. */
const one = (at: number, seconds: number): Visits => ({ count: 1, from: at, to: at, seconds: [seconds, seconds], gain: [4, 4] });
/** Smart codecs: tiny P-frames, and a keyframe only every so many seconds. */
const smart = { p: 700, i: 200_000 };
const held: Visits = { ...people(14), seconds: [60, 300], gain: [0.1, 0.35] };

const scenes = {
  // The bit rate is held, so movement hardly shows.
  steady: { visits: [held] },
  /** The same day with a connection that breaks a moment after a keyframe. */
  spike: { visits: [held], breaks: [h(3, 20)] },
  /** Movement that adds 4 % to a held bit rate. */
  faint: { visits: [{ ...held, gain: [0.07, 0.08] }] },
  variable: { wander: 0.03, visits: [people(60)] },
  empty: { wander: 0.03 },
  emptySteady: {},
  /** Movement nine tenths of the time, but for the night. */
  street: { wander: 0.03, visits: [{ count: 1500, from: h(5), to: h(24), seconds: [20, 180], gain: [0.5, 4] }] },
  /** The same without a quiet night. */
  highway: { wander: 0.03, visits: [{ count: 1900, from: 0, to: h(24), seconds: [20, 180], gain: [0.5, 4] }] },
  /** Three hours without a pause in the movement. */
  party: { wander: 0.03, visits: [{ count: 400, from: h(14), to: h(17), seconds: [20, 180], gain: [1, 4] }] },
  /** From 08:00 to 16:00 somebody works in the picture, three quarters of every hour without a pause. */
  works: { visits: [8, 9, 10, 11, 12, 13, 14, 15].map((hour) => one(h(hour), 2700)) },
  /** Somebody mows the lawn from 10:00 on, for 60, 90 and 180 minutes without a pause. */
  mow60: { visits: [one(h(10), 3600)] },
  mow90: { visits: [one(h(10), 5400)] },
  mow180: { visits: [one(h(10), 10_800)] },
  /** Something moves every second from 07:00 to 22:00. */
  traffic: { visits: [one(h(7), h(15))] },
  hour: { wander: 0.03, visits: [people(5, h(15), h(16))], span: [h(15), h(16)] },
  halfDay: { wander: 0.03, visits: [people(30, h(6), h(12))], span: [0, h(12)] },

  // Infrared: the still picture needs more at night, from one second to the next.
  night125: { still: infrared(1.25) },
  night200: { still: infrared(2) },
  night300: { still: infrared(3) },
  night125visits: { still: infrared(1.25), visits: [people(25)] },
  night200visits: { still: infrared(2), visits: [people(25)] },
  /** The light also fades over the 40 minutes before, and comes back like that. */
  fading: { still: (s) => (night(s) ? 2 : 1 + 0.5 * Math.max(0, 1 - (s - h(7)) / 2400, 1 - (h(17) - s) / 2400)) },
  /** Eight hours of daylight. */
  daylight: { still: light(h(8), h(16)) },
  /** Infrared, and footage of ten minutes in every thirty. */
  patchy: { still: infrared(2), off: (s) => s % 1800 >= 600 },
  /** Recorded at night until 06:00 and again from 14:00 on, with visits at 14:05 and 14:30. */
  gap: { still: infrared(2), visits: [one(h(14, 5), 120), one(h(14, 30), 120)], off: (s) => s >= h(6) && s < h(14) },
  // By day the picture needs more: leaves in the wind.
  windy: { still: wind },
  garden: { still: wind, visits: [one(h(11), 100), one(h(15), 70)] },
  gusts: { still: gusts, visits: [one(h(11), 100), one(h(15), 70)] },

  // Today, not over yet.
  /** 07:00: nobody came, and infrared went off at 06:40. */
  morning: { still: (s) => (s < h(6, 40) ? 2 : 1), span: [0, h(7)] },
  /** 17:10 and 17:20: nobody came, and infrared went on at 17:00. */
  dusk: { still: infrared(2), span: [0, h(17, 10)] },
  evening: { still: infrared(2), span: [0, h(17, 20)] },
  /** 20:30: a visit at 15:30, infrared at 17:00, and movement from 19:00 to 20:00. */
  later: { still: (s) => (s < h(17) ? 1 : 2), visits: [{ ...one(h(15, 30), 180), gain: [1.2, 1.2] }, one(h(19), 3600)], span: [0, h(20, 30)] },
  /** 15:00, and somebody has been there for a quarter of an hour. */
  now: { visits: [one(h(14, 45), 900)], span: [0, h(15)] },

  // Keyframes 4 s apart: two in one step, three in the next.
  keys4: { gop: 4, i: 120_000, visits: [people(60)] },
  keys4empty: { gop: 4, i: 120_000 },
  // Further apart than a step, so that some steps have none.
  keys12empty: { ...smart, gop: 12 },
  keys15empty: { ...smart, gop: 15 },
  keys18empty: { ...smart, gop: 18 },
  keys20empty: { ...smart, gop: 20 },
  keys25empty: { ...smart, gop: 25 },
  keys30empty: { ...smart, gop: 30 },
  keys45empty: { ...smart, gop: 45 },
  keys60empty: { ...smart, gop: 60 },
  keys20: { ...smart, gop: 20, visits: [{ ...people(8), gain: [3, 12] }] },
  keys30: { ...smart, gop: 30, visits: [{ ...people(8), gain: [3, 12] }] },
  keys60: { ...smart, gop: 60, visits: [{ ...people(8), gain: [3, 12] }] },
  /** Nobody but one passer-by of twenty seconds. */
  keys30glimpse: { ...smart, gop: 30, visits: [{ ...one(h(12, 0) + 5, 20), gain: [12, 12] }] },
  keys30night: { ...smart, gop: 30, still: infrared(2), visits: [{ ...people(8), gain: [3, 12] }] },

  // At the end, because a scene's place is its seed.
  /** The sun is on the picture for four hours, or for three. */
  sunNoon: { still: light(h(10), h(14)) },
  sunMorning: { still: light(h(7), h(10)) },
} satisfies Record<string, Camera>;

export type Scene = keyof typeof scenes;
export const sceneNames = Object.keys(scenes) as Scene[];

/** A seed per scene; the spike's day is the steady one but for the spike. */
const seedOf = (name: Scene) => 1 + sceneNames.indexOf(name);

const filmed = new Map<Scene, CameraDay>();

/** The scene's day; filmed once. */
export function cameraDay(name: Scene): CameraDay {
  if (!filmed.has(name)) filmed.set(name, film(name === "spike" ? seedOf("steady") : seedOf(name), scenes[name]));
  return filmed.get(name)!;
}
