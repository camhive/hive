import { afterEach, describe, expect, it } from "vitest";
import { dayStart, type TimelineMark } from "../src/lib/archive";
import { commonSource, eventRows, momentOf, type EventRow } from "../src/lib/eventRows";

// #267: the quiet event list. Motion nobody was seen in is one row an hour.
const day = dayStart("2026-11-09").getTime();
const at = (h: number, m = 0, s = 0) => day + ((h * 60 + m) * 60 + s) * 1000;
let id = 0;
const motion = (from: number, seconds = 3, source = "frames"): TimelineMark => ({ id: ++id, kind: "motion", at: from, end: from + seconds * 1000, ongoing: false, source });
const person = (from: number, seen?: TimelineMark): TimelineMark => ({ id: ++id, kind: "object.person", at: from, end: from + 5000, ongoing: false, person: { motion: seen } });
const time = (ms: number) => { const d = new Date(ms); return `${d.getHours()}:${String(d.getMinutes()).padStart(2, "0")}`; };
const told = (r: EventRow) => ("motions" in r ? `${time(r.from)} [${r.motions.map((m) => time(m.at)).join(" ")}] ${r.total / 1000}s` : `${time(r.mark.at)} ${r.mark.kind}`);

describe("the rows of the event list", () => {
  it("gathers an hour's motion into one row, newest first, with its total length", () => {
    expect(eventRows([motion(at(8, 0)), motion(at(8, 59, 59), 4), motion(at(9, 0), 2), motion(at(9, 30))]).map(told)).toEqual(["9:00 [9:30 9:00] 5s", "8:00 [8:59 8:00] 7s"]);
  });

  it("leaves a motion alone that is the only one of its hour, or still going on", () => {
    const going = { ...motion(at(9, 40)), ongoing: true };
    expect(eventRows([motion(at(8, 10)), motion(at(9, 10)), motion(at(9, 20)), going]).map(told)).toEqual(["9:40 motion", "9:00 [9:20 9:10] 6s", "8:10 motion"]);
  });

  it("puts persons and everything that is not motion before the motion of their hour", () => {
    const low: TimelineMark = { id: ++id, kind: "storage.low", at: at(8, 1), ongoing: true };
    expect(eventRows([low, person(at(8, 5)), motion(at(8, 10)), motion(at(8, 50)), person(at(9, 5))]).map(told)).toEqual(["9:05 object.person", "8:05 object.person", "8:01 storage.low", "8:00 [8:50 8:10] 6s"]);
  });

  it("keeps the only motion of an hour in its place in time", () => {
    expect(eventRows([person(at(8, 5)), motion(at(8, 10)), person(at(8, 15))]).map(told)).toEqual(["8:15 object.person", "8:10 motion", "8:05 object.person"]);
  });

  it("loses nothing and never has more than one gathered row an hour, however busy the day", () => {
    const marks = Array.from({ length: 900 }, (_, i) => motion(at(0, 0, i * 95)));
    const rows = eventRows(marks);
    expect(rows).toHaveLength(24);
    expect(rows.flatMap((r) => ("motions" in r ? r.motions : [r.mark])).map((m) => m.id).sort((a, b) => a - b)).toEqual(marks.map((m) => m.id));
  });

  it("does not depend on the order the events come in", () => {
    const marks = [motion(at(8, 10)), motion(at(8, 50)), person(at(8, 30)), motion(at(10))];
    expect(eventRows([...marks].reverse())).toEqual(eventRows(marks));
  });

  it("takes no time off for an end before the start", () => {
    expect(eventRows([motion(at(8, 10), -5), motion(at(8, 20), 3)]).map(told)).toEqual(["8:00 [8:20 8:10] 3s"]);
  });

  it("names the source of a gathered row only when its motions share it", () => {
    const source = (...m: TimelineMark[]) => eventRows(m).map((r) => ("motions" in r ? r.source : "none"));
    expect(source(motion(at(8, 1), 3, "camera"), motion(at(8, 2), 3, "camera"))).toEqual(["camera"]);
    expect(source(motion(at(8, 1), 3, "camera"), motion(at(8, 2)))).toEqual([undefined]);
  });
});

describe("the hour of a row where clocks change", () => {
  const zone = process.env.TZ;
  afterEach(() => { process.env.TZ = zone; if (zone === undefined) delete process.env.TZ; });

  it("keeps the two hours from 2 to 3 of the autumn night apart", () => {
    process.env.TZ = "Europe/Berlin";
    const utc = (h: number, m: number) => Date.UTC(2026, 9, 25, h, m);
    const rows = eventRows([motion(utc(0, 10)), motion(utc(0, 50)), motion(utc(1, 10)), motion(utc(1, 50))]);
    expect(rows.map((r) => "motions" in r && r.from)).toEqual([utc(1, 0), utc(0, 0)]);
  });

  it("begins on the full hour, whatever part of a second the motion began at", () => {
    expect(eventRows([motion(at(8, 10) + 250), motion(at(8, 20) + 700)])).toMatchObject([{ from: at(8), motions: [{}, {}] }]);
  });

  it("follows the clock where zones are half an hour off", () => {
    process.env.TZ = "Asia/Kolkata";
    const utc = (h: number, m: number) => Date.UTC(2026, 10, 9, h, m);
    expect(eventRows([motion(utc(2, 20)), motion(utc(2, 35)), motion(utc(3, 20))]).map(told)).toEqual(["8:00 [8:50 8:05] 6s", "7:50 motion"]);
  });
});

describe("the source of the whole day", () => {
  it("is said once when several motions share it, a person's motion included", () => {
    expect(commonSource([motion(at(8)), motion(at(9))])).toBe("frames");
    expect(commonSource([motion(at(8)), person(at(9), motion(at(9)))])).toBe("frames");
  });

  it("is not one when they differ, when one does not tell, or when there is only one motion", () => {
    expect(commonSource([motion(at(8)), motion(at(9), 3, "camera")])).toBeUndefined();
    expect(commonSource([motion(at(8)), person(at(9), motion(at(9), 3, "camera"))])).toBeUndefined();
    expect(commonSource([motion(at(8)), { ...motion(at(9)), source: undefined }])).toBeUndefined();
    expect(commonSource([motion(at(8))])).toBeUndefined();
    expect(commonSource([])).toBeUndefined();
  });

  it("counts a motion once in which two persons were seen", () => {
    const m = motion(at(9));
    expect(commonSource([person(at(9), m), person(at(9, 1), m)])).toBeUndefined();
  });
});

describe("where a pick lands", () => {
  it("is the start of what is picked, and for a person five seconds before the first sighting", () => {
    expect(momentOf(motion(at(8, 10)))).toEqual(new Date(at(8, 10)));
    expect(momentOf(person(at(8, 13)))).toEqual(new Date(at(8, 12, 55)));
  });
});
