import { cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, expect, it } from "vitest";
import { Timeline } from "../src/components/Timeline";
import { activityRuns, coverage, dayKey } from "../src/lib/archive";
import { cameraDay, day, h } from "./activity-days";

afterEach(cleanup);

it("keeps the wave's heights when the timeline is zoomed (#266)", async () => {
  const footage = cameraDay("variable").segments;
  const noon = new Date(day.getTime() + h(12, 5) * 1000);
  render(<Timeline day={dayKey(day)} ranges={coverage(footage, day)} events={[]} position={noon} onSeek={() => undefined} activity={activityRuns(footage, day)} />);
  /** The heights of each ten-minute run drawn, without its place in time. */
  const heights = () => screen.getAllByTestId("activity-video").map((p) => [...p.getAttribute("d")!.matchAll(/L[^,]+,([\d.]+)/g)].map((m) => m[1]).join(" "));
  const whole = heights();
  expect(whole).toHaveLength(144);
  await userEvent.click(screen.getByRole("button", { name: "1h" })); // 11:35 to 12:35
  expect(heights()).toEqual(whole.slice(69, 76));
});
