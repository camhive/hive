import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createMemoryHistory } from "@tanstack/react-router";
import { QueryClient } from "@tanstack/react-query";
import { App } from "../src/App";
import { makeRouter } from "../src/router";

const AGAIN = "Send the code again";
const accepted = () => new Response(JSON.stringify({ status: "confirmation_sent" }), { status: 202, headers: { "Content-Type": "application/json" } });
// As the cloud's limiter of /v1/auth sends it (internal/cloud/ratelimit).
const limited = () => new Response(`{"error":{"code":"rate_limited","message":"too many requests"}}\n`, { status: 429, headers: { "Content-Type": "text/plain; charset=utf-8", "Retry-After": "60" } });

/** Opens the page against a cloud that gives `answers` to /v1/auth/resend; returns the addresses it was asked for. */
async function openConfirm(path: string, ...answers: (() => Response | Promise<Response>)[]) {
  const asked: string[] = [];
  vi.stubGlobal("fetch", (async (input: RequestInfo | URL, init?: RequestInit) => {
    const req = new Request(input, init);
    const answer = `${req.method} ${new URL(req.url).pathname}` === "POST /v1/auth/resend" ? answers.shift() : undefined;
    if (!answer) return new Response(JSON.stringify({ error: { code: "unauthenticated", message: "" } }), { status: 401, headers: { "Content-Type": "application/json" } });
    asked.push(((await req.json()) as { email: string }).email);
    return answer();
  }) as typeof fetch);
  render(<App router={makeRouter(createMemoryHistory({ initialEntries: [path] }))} queryClient={new QueryClient({ defaultOptions: { queries: { retry: false } } })} />);
  await screen.findByLabelText("Confirmation code");
  return asked;
}

describe("confirm page: send the code again", () => {
  beforeEach(() => { vi.useFakeTimers({ shouldAdvanceTime: true }); });
  afterEach(() => { cleanup(); vi.useRealTimers(); vi.unstubAllGlobals(); });
  const user = userEvent.setup({ advanceTimers: (ms) => vi.advanceTimersByTime(ms) });

  it("asks for a new code, does not claim that the account exists, and pauses for a minute", async () => {
    const asked = await openConfirm("/confirm?email=anna%40example.de", accepted, accepted);

    await user.click(screen.getByRole("button", { name: AGAIN }));
    expect(await screen.findByRole("status")).toHaveTextContent(/^If anna@example\.de is waiting to be confirmed, a new code is on its way/);
    expect(asked).toEqual(["anna@example.de"]);

    expect(screen.getByRole("button", { name: AGAIN })).toBeDisabled();
    await act(() => vi.advanceTimersByTimeAsync(55_000));
    expect(screen.getByRole("button", { name: AGAIN })).toBeDisabled();
    await act(() => vi.advanceTimersByTimeAsync(6_000));
    await user.click(screen.getByRole("button", { name: AGAIN }));
    expect(asked).toEqual(["anna@example.de", "anna@example.de"]);
  });

  it("asks for the address when the page does not know it, and sends the one typed in", async () => {
    const asked = await openConfirm("/confirm", accepted);

    await user.click(screen.getByRole("button", { name: AGAIN }));
    expect(asked).toEqual([]);

    await user.type(screen.getByLabelText("E-mail"), "ben@example.de");
    await user.click(screen.getByRole("button", { name: AGAIN }));
    expect(await screen.findByRole("status")).toHaveTextContent("ben@example.de");
    expect(asked).toEqual(["ben@example.de"]);
  });

  it("shows the cloud's rate limit, claims nothing was sent, and pauses too", async () => {
    await openConfirm("/confirm?email=anna%40example.de", limited);

    await user.click(screen.getByRole("button", { name: AGAIN }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Slow down a little.");
    expect(screen.getByRole("status")).toHaveTextContent(/^You can ask for another code in a minute\.$/);
    expect(screen.getByRole("button", { name: AGAIN })).toBeDisabled();
  });

  it("takes one request at a time and drops the old message when a later one is refused", async () => {
    let answer = (_: Response) => {};
    const asked = await openConfirm("/confirm?email=anna%40example.de", () => new Promise((resolve) => { answer = resolve; }), limited);

    await user.click(screen.getByRole("button", { name: AGAIN }));
    await waitFor(() => expect(asked).toHaveLength(1));
    expect(screen.getByRole("button", { name: AGAIN })).toBeDisabled();
    answer(accepted());
    expect(await screen.findByText(/on its way/)).toBeInTheDocument();

    await act(() => vi.advanceTimersByTimeAsync(61_000));
    await user.click(screen.getByRole("button", { name: AGAIN }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Slow down a little.");
    expect(screen.queryByText(/on its way/)).not.toBeInTheDocument();
  });

  it("lets the user try again at once when the cloud was not reached", async () => {
    const asked = await openConfirm("/confirm?email=anna%40example.de", () => { throw new TypeError("Failed to fetch"); }, accepted);

    await user.click(screen.getByRole("button", { name: AGAIN }));
    expect(await screen.findByRole("alert")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: AGAIN }));
    expect(await screen.findByRole("status")).toHaveTextContent(/on its way/);
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    expect(asked).toHaveLength(2);
  });
});
