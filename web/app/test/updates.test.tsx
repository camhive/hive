import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createMemoryHistory } from "@tanstack/react-router";
import { QueryClient } from "@tanstack/react-query";
import { App } from "../src/App";
import i18n from "../src/i18n";
import { makeRouter } from "../src/router";
import { transport } from "../src/lib/transport";
import { resetCloudForTest } from "../src/lib/cloud";

const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
const baseHive = { id: "hv_1", name: "Home", status: "active", online: true, claimed_at: "2026-11-09T00:00:00Z", version: "0.1.6",
  lan: { host: "hv_1.h.camhive.app", port: 16017, addrs: ["192.168.1.20"] }, relay_host: "hv_1.relay.camhive.app" };

type Status = Record<string, unknown>;

function stub(hive: Record<string, unknown>, status: Status) {
  const calls: string[] = [];
  let current = { ...status };
  vi.stubGlobal("fetch", (async (input: RequestInfo | URL, init?: RequestInit) => {
    const req = new Request(input, init);
    const u = new URL(req.url);
    const body = req.method === "PUT" ? await req.text() : "";
    calls.push(`${req.method} ${u.pathname}${body ? " " + body : ""}`);
    if (u.host === "hv_1.h.camhive.app:16017") {
      switch (`${req.method} ${u.pathname}`) {
        case "GET /healthz": return json(200, {});
        case "GET /v0/hive/updates": return json(200, current);
        case "GET /v0/cameras": return json(200, [{ id: "cam_1", name: "Front door", group: "", enabled: true }]);
        case "PUT /v0/hive/updates": {
          const s = JSON.parse(body) as Status;
          if (s.update_window === "05:00-05:00") return json(400, { code: "invalid_update_window", message: "" });
          current = { ...current, ...s };
          return json(200, current);
        }
        case "POST /v0/hive/updates/install": return json(202, {});
        default: return json(404, { code: "not_found", message: "" });
      }
    }
    switch (`${req.method} ${u.pathname}`) {
      case "GET /v1/me": return json(200, { id: "acc_1", email: "anna@example.de", locale: "en", totp_enabled: false, created_at: "" });
      case "GET /v1/hives": return json(200, { hives: [hive], shared: [] });
      case "POST /v1/hives/hv_1/access": return json(201, { token: "tok", session_id: "s_1", expires_at: new Date(Date.now() + 900_000).toISOString(), offline: false, role: "owner", cameras: ["*"], hive, quality: "full", ice_servers: [] });
      default: return json(404, { error: { code: "not_found", message: "" } });
    }
  }) as typeof fetch);
  return calls;
}

function mount() {
  transport.invalidateAll();
  const router = makeRouter(createMemoryHistory({ initialEntries: ["/hives/hv_1/settings"] }));
  render(<App router={router} queryClient={new QueryClient({ defaultOptions: { queries: { retry: false } } })} />);
  return userEvent.setup();
}

beforeEach(() => { resetCloudForTest(); localStorage.clear(); });
afterEach(async () => { cleanup(); await new Promise((r) => setTimeout(r, 30)); vi.unstubAllGlobals(); });

const status: Status = { updates: "automatic", update_window: "02:00-05:00", update_channel: "stable", running: "0.1.6", supported: true,
  last: { action: "update.applied", from: "0.1.5", to: "0.1.6", at: "2026-11-15T02:10:00Z" } };

describe("updates in the hive settings (#82)", () => {
  it("lets the owner change mode, window and channel, refuses a bad window, and installs an offered update", async () => {
    const calls = stub({ ...baseHive, capabilities: ["updates", "archive.delete"] }, { ...status, available: "0.1.7", updates: "manual" });
    const user = mount();
    const section = await screen.findByRole("region", { name: "Updates" });
    // #174: the row says what runs, how it updates and what waits before it is opened.
    await waitFor(() => expect(within(section).getByTestId("updates-row-state")).toHaveTextContent("0.1.6, manual, 0.1.7 available"));
    await user.click(within(section).getByRole("button", { name: "Manage updates…" }));

    expect(await within(section).findByTestId("update-last")).toBeInTheDocument();
    expect(within(section).getByTestId("update-last")).toHaveTextContent("Updated from 0.1.5 to 0.1.6");
    expect(within(section).getByTestId("update-available")).toHaveTextContent("Version 0.1.7 is available.");

    await user.selectOptions(within(section).getByLabelText("Install updates"), "automatic");
    await user.clear(within(section).getByLabelText("From"));
    await user.type(within(section).getByLabelText("From"), "05:00");
    await user.click(within(section).getByRole("button", { name: "Save" }));
    expect(await within(section).findByRole("alert")).toHaveTextContent("The update window needs two different times");

    await user.clear(within(section).getByLabelText("From"));
    await user.type(within(section).getByLabelText("From"), "22:00");
    await user.clear(within(section).getByLabelText("To"));
    await user.type(within(section).getByLabelText("To"), "23:30");
    await user.selectOptions(within(section).getByLabelText("Channel"), "beta");
    await user.click(within(section).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls).toContain(`PUT /v0/hive/updates {"updates":"automatic","update_window":"22:00-23:30","update_channel":"beta"}`));
    await waitFor(() => expect(within(section).queryByRole("alert")).toBeNull());
    expect(within(section).getByTestId("updates-row-state")).toHaveTextContent("0.1.6, automatic, window 22:00–23:30");

    await user.click(within(section).getByRole("button", { name: "Update now" }));
    await waitFor(() => expect(calls).toContain("POST /v0/hive/updates/install"));
    expect(await within(section).findByText(/installs it within a minute/)).toBeInTheDocument();
  });

  it("says why a build never updates and when a change needs a restart", async () => {
    stub({ ...baseHive, capabilities: ["updates"] }, { ...status, supported: false, unsupported_reason: "dev_build", last: undefined });
    let user = mount();
    let section = await screen.findByRole("region", { name: "Updates" });
    await user.click(within(section).getByRole("button", { name: "Manage updates…" }));
    expect(await within(section).findByText(/development build/)).toBeInTheDocument();
    expect(within(section).queryByRole("button", { name: "Update now" })).toBeNull();
    cleanup();

    stub({ ...baseHive, capabilities: ["updates"] }, { ...status, settings_need_restart: true });
    user = mount();
    section = await screen.findByRole("region", { name: "Updates" });
    await user.click(within(section).getByRole("button", { name: "Manage updates…" }));
    expect(await within(section).findByText(/apply after the hive's service restarts/)).toBeInTheDocument();
  });

  it("says when a waiting update installs, when one needs a package, and offers Update now only for what can install", async () => {
    stub({ ...baseHive, capabilities: ["updates"] }, { ...status, available: "0.1.8", needs_package: "0.2.0" });
    let user = mount();
    let section = await screen.findByRole("region", { name: "Updates" });
    await user.click(within(section).getByRole("button", { name: "Manage updates…" }));
    expect(await within(section).findByTestId("update-available")).toHaveTextContent("Version 0.1.8 installs in the update window, 02:00 to 05:00.");
    expect(within(section).getByTestId("update-needs-package")).toHaveTextContent("Version 0.2.0 needs a newer hive-updater");
    expect(within(section).getByRole("button", { name: "Update now" })).toBeInTheDocument();
    cleanup();

    stub({ ...baseHive, capabilities: ["updates"] }, status);
    user = mount();
    section = await screen.findByRole("region", { name: "Updates" });
    await user.click(within(section).getByRole("button", { name: "Manage updates…" }));
    expect(await within(section).findByText("No update is waiting.")).toBeInTheDocument();
    expect(within(section).queryByRole("button", { name: "Update now" })).toBeNull();
  });

  it("asks an old hive to be updated by hand, and offers Update now where the hive can", async () => {
    stub({ ...baseHive, version: "0.1.5", capabilities: undefined }, status);
    mount();
    const old = await screen.findByRole("region", { name: "Updates" });
    expect(within(old).getByRole("note")).toHaveTextContent("This needs hive version 0.1.7 or later; this hive runs 0.1.5.");
    expect(within(old).queryByRole("button", { name: "Update now" })).toBeNull();
    cleanup();

    const calls = stub({ ...baseHive, capabilities: ["updates"] }, status); // no archive.delete
    const user = mount();
    const deletion = await screen.findByRole("region", { name: "Delete recordings" });
    await user.click(within(deletion).getByRole("button", { name: "Update now" }));
    await waitFor(() => expect(calls).toContain("POST /v0/hive/updates/install"));
  });

  it("says that an update was not compared by its cameras and why, in both languages (#252)", async () => {
    const shown = async (not_compared: string | undefined, name: string, button: string) => {
      cleanup();
      stub({ ...baseHive, capabilities: ["updates"] }, { ...status, last: { action: "update.applied", from: "0.1.14", to: "0.1.15", at: "2026-12-27T02:10:00Z", not_compared } });
      const user = mount();
      const section = await screen.findByRole("region", { name });
      await user.click(await within(section).findByRole("button", { name: button }));
      expect(await within(section).findByTestId("update-last")).toHaveTextContent("0.1.15");
      return within(section).queryByTestId("update-not-compared")?.textContent;
    };
    expect(await shown("crashing", "Updates", "Manage updates…")).toBe("Version 0.1.14 was not running properly: it kept stopping. So the cameras were not compared. Please check that they record.");
    expect(await shown("no_answer", "Updates", "Manage updates…")).toBe("Version 0.1.14 was not running properly: it did not answer its updater. So the cameras were not compared. Please check that they record.");
    expect(await shown("waits_for_disk", "Updates", "Manage updates…")).toBe("Version 0.1.14 was not running properly: it waited for its data disk for a day. So the cameras were not compared. Please check that they record.");
    expect(await shown(undefined, "Updates", "Manage updates…")).toBeUndefined();
    await i18n.changeLanguage("de");
    try {
      expect(await shown("crashing", "Updates", "Updates verwalten…")).toBe("Version 0.1.14 lief nicht richtig: Sie ist immer wieder abgebrochen. Deshalb wurden die Kameras nicht verglichen. Bitte prüfen Sie, ob sie aufnehmen.");
      expect(await shown("no_answer", "Updates", "Updates verwalten…")).toBe("Version 0.1.14 lief nicht richtig: Sie hat ihrem Updater nicht geantwortet. Deshalb wurden die Kameras nicht verglichen. Bitte prüfen Sie, ob sie aufnehmen.");
      expect(await shown("waits_for_disk", "Updates", "Updates verwalten…")).toBe("Version 0.1.14 lief nicht richtig: Sie hat einen Tag lang auf die Festplatte mit ihren Daten gewartet. Deshalb wurden die Kameras nicht verglichen. Bitte prüfen Sie, ob sie aufnehmen.");
    } finally {
      await i18n.changeLanguage("en");
    }
  });

  it("says that an update waits and until when, in both languages (#252)", async () => {
    const until = new Date(Date.now() + 240_000).toISOString();
    const at = (lng: string) => new Date(until).toLocaleTimeString(lng, { hour: "2-digit", minute: "2-digit" });
    const shown = async (reason: string, name: string, button: string) => {
      cleanup();
      stub({ ...baseHive, capabilities: ["updates"] }, { ...status, put_off: { version: "0.1.7", reason, until } });
      const user = mount();
      const section = await screen.findByRole("region", { name });
      await user.click(await within(section).findByRole("button", { name: button }));
      return (await within(section).findByTestId("update-available")).textContent;
    };
    expect(await shown("starting", "Updates", "Manage updates…")).toBe(`Version 0.1.7 waits: the hive has just started, and its updater first has to see which cameras record. It goes on by itself by ${at("en")}.`);
    expect(await shown("no_answer", "Updates", "Manage updates…")).toBe(`Version 0.1.7 was put off: the hive does not answer its updater, which could then not notice a broken update. The next try is by ${at("en")}. The first try after two hours without an answer installs the update anyway.`);
    expect(await shown("disk", "Updates", "Manage updates…")).toBe("Version 0.1.7 was put off: the hive's data disk was missing. The update is tried again when the disk is back, and installed without comparing cameras if it stays away for a day.");
    expect(await shown("held", "Updates", "Manage updates…")).toBe("Version 0.1.7 waits: it kept standing still on this computer. The hive first checks whether the version running now does so too; if that one runs well for an hour, version 0.1.7 is not installed again.");
    await i18n.changeLanguage("de");
    try {
      expect(await shown("starting", "Updates", "Updates verwalten…")).toBe(`Version 0.1.7 wartet: Der Hive ist gerade erst gestartet, und sein Updater muss zuerst sehen, welche Kameras aufnehmen. Es geht bis ${at("de")} Uhr von selbst weiter.`);
      expect(await shown("no_answer", "Updates", "Updates verwalten…")).toBe(`Version 0.1.7 wurde verschoben: Der Hive antwortet seinem Updater nicht, der ein fehlerhaftes Update dann nicht bemerken könnte. Der nächste Versuch kommt bis ${at("de")} Uhr. Der erste Versuch nach zwei Stunden ohne Antwort installiert das Update trotzdem.`);
      expect(await shown("disk", "Updates", "Updates verwalten…")).toBe("Version 0.1.7 wurde verschoben: Die Festplatte mit den Daten des Hives fehlte. Das Update wird erneut versucht, sobald sie wieder da ist, und ohne Vergleich der Kameras installiert, wenn sie einen Tag lang fehlt.");
      expect(await shown("held", "Updates", "Updates verwalten…")).toBe("Version 0.1.7 wartet: Sie ist auf diesem Computer immer wieder stehen geblieben. Der Hive prüft zuerst, ob die jetzt laufende Version das auch tut; läuft diese eine Stunde lang gut, wird Version 0.1.7 nicht noch einmal installiert.");
    } finally {
      await i18n.changeLanguage("en");
    }
  });

  it("says that a version does not run well and stays, and why, in both languages (#283)", async () => {
    const at = "2026-12-27T02:10:00Z";
    const shown = async (reason: string, button: string) => {
      cleanup();
      stub({ ...baseHive, capabilities: ["updates"] }, { ...status, last: { action: "update.not_rolled_back", from: "0.1.14", to: "0.1.15", at, reason } });
      const user = mount();
      const section = await screen.findByRole("region", { name: "Updates" });
      await user.click(await within(section).findByRole("button", { name: button }));
      return (await within(section).findByTestId("update-last")).textContent;
    };
    expect(await shown("crashing", "Manage updates…")).toBe(`Version 0.1.15 keeps standing still, and the hive restarts it each time. It did not go back to version 0.1.14 on ${new Date(at).toLocaleString("en")}, because that one kept stopping. A newer version will replace it.`);
    expect(await shown("no_answer", "Manage updates…")).toBe(`Version 0.1.15 keeps standing still, and the hive restarts it each time. It did not go back to version 0.1.14 on ${new Date(at).toLocaleString("en")}, because that one did not answer its updater. A newer version will replace it.`);
    expect(await shown("not_written", "Manage updates…")).toBe(`Version 0.1.15 did not run well, but the hive could not go back to version 0.1.14 on ${new Date(at).toLocaleString("en")}: its updater cannot write to the disk. It tries again by itself. Please check the disk of the computer.`);
    expect(await shown("no_version", "Manage updates…")).toBe(`Version 0.1.15 does not run well, and version 0.1.14 is no longer stored to go back to (${new Date(at).toLocaleString("en")}). A newer version will replace it.`);
    await i18n.changeLanguage("de");
    try {
      expect(await shown("crashing", "Updates verwalten…")).toBe(`Version 0.1.15 bleibt immer wieder stehen, und der Hive startet sie jedes Mal neu. Er ist am ${new Date(at).toLocaleString("de")} nicht zu Version 0.1.14 zurückgekehrt, weil diese sich immer wieder beendet hat. Eine neuere Version wird sie ersetzen.`);
      expect(await shown("no_answer", "Updates verwalten…")).toBe(`Version 0.1.15 bleibt immer wieder stehen, und der Hive startet sie jedes Mal neu. Er ist am ${new Date(at).toLocaleString("de")} nicht zu Version 0.1.14 zurückgekehrt, weil diese ihrem Updater nicht geantwortet hat. Eine neuere Version wird sie ersetzen.`);
      expect(await shown("not_written", "Updates verwalten…")).toBe(`Version 0.1.15 lief nicht gut, aber der Hive konnte am ${new Date(at).toLocaleString("de")} nicht zu Version 0.1.14 zurückkehren: Sein Updater kann nicht auf die Festplatte schreiben. Er versucht es von selbst wieder. Bitte prüfen Sie die Festplatte des Computers.`);
      expect(await shown("no_version", "Updates verwalten…")).toBe(`Version 0.1.15 läuft nicht gut, und Version 0.1.14 ist nicht mehr gespeichert, um zu ihr zurückzukehren (${new Date(at).toLocaleString("de")}). Eine neuere Version wird sie ersetzen.`);
    } finally {
      await i18n.changeLanguage("en");
    }
  });

  it("says which cameras a rollback was for and why, in both languages (#252)", async () => {
    const back = { action: "update.rolled_back", from: "0.1.14", to: "0.1.15", at: "2026-12-27T02:10:00Z" };
    const open = async (last: Status, name: string, button: string) => {
      stub({ ...baseHive, capabilities: ["updates"] }, { ...status, last });
      const user = mount();
      const section = await screen.findByRole("region", { name });
      await user.click(await within(section).findByRole("button", { name: button }));
      expect(await within(section).findByTestId("update-last")).toHaveTextContent("0.1.15");
      return section;
    };
    // cam_1 has a name; cam_2 was removed since; cam_3's reason is a newer hive's.
    const cameras = [{ camera: "cam_1", reason: "no_video" }, { camera: "cam_2" }, { camera: "cam_3", reason: "out_of_paper" }, { camera: "cam_4", reason: "redirect", same_rule: true }];
    let section = await open({ ...back, cameras }, "Updates", "Manage updates…");
    await waitFor(() => expect(within(section).getAllByRole("listitem").map((i) => i.textContent)).toEqual([
      "Front door: The hive reaches the camera but gets no video.",
      "cam_2: The new version gave no reason.",
      "cam_3: The hive could not tell why.",
      "cam_4: The camera refers the hive to another address. Version 0.1.14 has the same rule: either version 0.1.15 applies it wrongly, or the camera changed during the update.",
    ]));
    expect(within(section).getByTestId("update-missing")).toHaveTextContent("These cameras recorded before, but not with version 0.1.15:");
    cleanup();

    section = await open(back, "Updates", "Manage updates…"); // the version died, or the updater is older
    expect(within(section).queryByTestId("update-missing")).toBeNull();
    cleanup();

    await i18n.changeLanguage("de");
    try {
      section = await open({ ...back, cameras: cameras.filter((c) => c.camera !== "cam_3") }, "Updates", "Updates verwalten…");
      await waitFor(() => expect(within(section).getAllByRole("listitem").map((i) => i.textContent)).toEqual([
        "Front door: Der Hive erreicht die Kamera, bekommt aber kein Video.",
        "cam_2: Die neue Version hat keinen Grund genannt.",
        "cam_4: Die Kamera verweist den Hive an eine andere Adresse. Version 0.1.14 hat dieselbe Regel: Entweder wendet Version 0.1.15 sie falsch an, oder die Kamera hat sich während des Updates geändert.",
      ]));
      expect(within(section).getByTestId("update-missing")).toHaveTextContent("Diese Kameras haben vorher aufgenommen, mit Version 0.1.15 aber nicht:");
    } finally {
      await i18n.changeLanguage("en");
    }
  });
});
