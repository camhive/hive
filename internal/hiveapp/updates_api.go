package hiveapp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/camhive/hive/internal/auth"
	"github.com/camhive/hive/internal/hiveconfig"
	"github.com/camhive/hive/internal/store"
	"github.com/camhive/hive/internal/update"
	"github.com/camhive/hive/internal/update/journal"
)

// UpdateControl is the owner's handle on hive-updater (#82, ADR-0018 §6):
// the update settings in hive.yaml, which the updater reads at every
// check, and the request to update now that `hive update` writes too.
type UpdateControl struct {
	Paths hiveconfig.Paths // hive.yaml
	Dir   string           // hive-updater's directory
	// Launched is CAMHIVE_UPDATER as hive-updater set it when it started
	// this hive (update.LaunchedEnv): on, dev_build or no_root; "" when it
	// did not set it.
	Launched string

	mu sync.Mutex // one change of hive.yaml at a time
}

// updateStatus is GET /v0/hive/updates.
type updateStatus struct {
	hiveconfig.UpdateSettings
	Running           string `json:"running"`
	Supported         bool   `json:"supported"`
	UnsupportedReason string `json:"unsupported_reason,omitempty"`
	// SettingsNeedRestart: the running updater reads hive.yaml only at
	// start (older than v0.1.7).
	SettingsNeedRestart bool `json:"settings_need_restart,omitempty"`
	UpdateReports
}

// UpdateReports is what hive-updater reported into the action log.
type UpdateReports struct {
	// Available is waiting: in manual mode for Update now, in automatic
	// mode for the update window.
	Available string `json:"available,omitempty"`
	// NeedsPackage needs a newer hive-updater than this one: a package
	// install, not Update now.
	NeedsPackage string `json:"needs_package,omitempty"`
	// PutOff is an update that waits for its next try.
	PutOff *PutOffUpdate `json:"put_off,omitempty"`
	Last   *LastUpdate   `json:"last,omitempty"`
	// LastRestart is the last time hive-updater ended this hive because it
	// stood still (#283).
	LastRestart *WatchdogRestart `json:"last_restart,omitempty"`
}

// WatchdogRestart is the updater's last watchdog.restarted (ADR-0018, amendment
// 2026-12-27).
type WatchdogRestart struct {
	At      time.Time `json:"at"`
	Why     string    `json:"why"`            // no_answer | stalled
	Part    string    `json:"part,omitempty"` // what stood still, when the hive said it
	Seconds int       `json:"silent_s"`       // for how long, when it was ended
	// GaveUp: it hung again after that, and was not restarted at once.
	GaveUp bool `json:"gave_up,omitempty"`
}

// PutOffUpdate is an update that hive-updater put off, because this hive could
// not say which cameras record (ADR-0018, amendment 2026-12-26, point 6).
type PutOffUpdate struct {
	Version string    `json:"version"`
	Reason  string    `json:"reason"` // starting | no_answer | disk | held
	Until   time.Time `json:"until"`  // the next try is no later
}

// LastUpdate is the updater's last update.applied, update.rolled_back or
// update.not_rolled_back.
type LastUpdate struct {
	Action string    `json:"action"`
	From   string    `json:"from"`
	To     string    `json:"to"`
	At     time.Time `json:"at"`
	// Cameras are those a rollback was for (ADR-0018, amendment 2026-12-26);
	// none when the new version died, never answered, or an older updater ran.
	Cameras []update.MissingCamera `json:"cameras,omitempty"`
	// NotCompared: the version before did not work (crashing, no_answer or
	// waits_for_disk), so
	// this one was kept without comparing cameras.
	NotCompared string `json:"not_compared,omitempty"`
	// Reason is why a version that does not run well stays (update.not_rolled_back):
	// not_written, no_version, or what the version before did, crashing or no_answer.
	Reason string `json:"reason,omitempty"`
}

// updaterState says whether hive-updater updates this hive and, if not,
// why (dev_build and no_root are the updater's own verdict); needRestart
// when an updater older than v0.1.7 runs it, which never sets
// CAMHIVE_UPDATER and reads hive.yaml only at start.
func (u *UpdateControl) updaterState() (unsupported string, needRestart bool) {
	switch {
	case u.Launched == "on":
		return "", false
	case u.Launched != "":
		return u.Launched, false
	}
	if _, err := os.Stat(u.Dir); err != nil {
		return "no_updater", false
	}
	if announced, _ := journal.Announced(u.Dir); announced != "" {
		return "no_updater", false // a current updater runs, but not this hive (`hive run`)
	}
	return "", true
}

// ownerUpdates answers 403 unless the caller is the owner signed in
// through Camhive, 503 without an UpdateControl; otherwise it returns the
// control. A local emergency session (#57) is refused: it exists to reach
// recordings while the cloud is down, and updates need the internet.
func (a *api) ownerUpdates(w http.ResponseWriter, r *http.Request) *UpdateControl {
	c := claimsFrom(r)
	switch {
	case c.Role != auth.RoleOwner || c.Local:
		writeError(w, http.StatusForbidden, "forbidden", "only the owner, signed in through Camhive, can manage updates")
	case a.d.Updates == nil || a.d.Store == nil:
		writeError(w, http.StatusServiceUnavailable, "not_ready", "updates are not available yet")
	default:
		return a.d.Updates
	}
	return nil
}

func (a *api) getUpdates(w http.ResponseWriter, r *http.Request) {
	if u := a.ownerUpdates(w, r); u != nil {
		a.writeUpdateStatus(w, r, u)
	}
}

func (a *api) setUpdates(w http.ResponseWriter, r *http.Request) {
	u := a.ownerUpdates(w, r)
	if u == nil {
		return
	}
	var in hiveconfig.UpdateSettings
	if !decodeJSON(w, r, &in) {
		return
	}
	u.mu.Lock()
	err := hiveconfig.SaveUpdateSettings(u.Paths, in)
	u.mu.Unlock()
	switch {
	case errors.Is(err, hiveconfig.ErrUpdateWindow):
		writeError(w, http.StatusBadRequest, "invalid_update_window", "update_window must look like 02:00-05:00, two different times")
		return
	case errors.Is(err, hiveconfig.ErrUpdateSettings):
		writeError(w, http.StatusBadRequest, "invalid", err.Error())
		return
	case err != nil:
		a.d.Logger.Error("update settings", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "the update settings could not be stored")
		return
	}
	a.record(r, "update.settings_changed", "hive", map[string]any{"updates": in.Updates, "update_window": in.UpdateWindow, "update_channel": in.UpdateChannel})
	a.writeUpdateStatus(w, r, u)
}

func (a *api) installUpdate(w http.ResponseWriter, r *http.Request) {
	u := a.ownerUpdates(w, r)
	if u == nil {
		return
	}
	if why, _ := u.updaterState(); why != "" {
		writeError(w, http.StatusConflict, "updates_unavailable", "this hive does not update itself ("+why+")")
		return
	}
	if err := journal.RequestUpdate(u.Dir); err != nil {
		a.d.Logger.Error("update request", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "the update request could not be written")
		return
	}
	a.record(r, "update.requested", "hive", nil)
	writeJSON(w, http.StatusAccepted, map[string]any{})
}

func (a *api) writeUpdateStatus(w http.ResponseWriter, r *http.Request, u *UpdateControl) {
	cfg, _, err := hiveconfig.Load(u.Paths)
	if err != nil {
		a.d.Logger.Error("update settings", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "hive.yaml could not be read")
		return
	}
	reports, err := a.updateReports(r.Context())
	if err != nil {
		a.d.Logger.Error("action log", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "the activity log could not be read")
		return
	}
	why, restart := u.updaterState()
	st := updateStatus{UpdateSettings: cfg.UpdateSettings(), Running: a.d.Version, Supported: why == "", UnsupportedReason: why, SettingsNeedRestart: restart}
	st.UpdateReports = reports
	writeJSON(w, http.StatusOK, st)
}

// updateReports reads what hive-updater reported about this hive.
func (a *api) updateReports(ctx context.Context) (UpdateReports, error) {
	recent, err := a.d.Store.Actions().RecentOf(ctx, []string{"update.applied", "update.rolled_back", "update.not_rolled_back", "update.available", "update.needs_package", "update.put_off", "watchdog.restarted", "watchdog.gave_up"}, 100)
	if err != nil {
		return UpdateReports{}, err
	}
	return reported(a.d.Version, recent, time.Now()), nil
}

// WaitingReports is what hive-updater reported to a hive that waits for its data
// disk, read from the updater's journal: the action log is on that disk. What
// was put off is so for as long as the hive waits, whenever that was reported.
func WaitingReports(running string, entries []journal.Entry) *UpdateReports {
	if len(entries) == 0 {
		return nil
	}
	recent := make([]store.Action, 0, len(entries))
	for _, e := range slices.Backward(entries) {
		raw, _ := json.Marshal(e.Data)
		recent = append(recent, store.Action{Action: e.Kind, At: e.At, Details: raw})
	}
	out := reported(running, recent, time.Time{})
	return &out
}

// reported reads what hive-updater reported (newest first): the version
// waiting and the one that needs a package, each newer than what runs and
// not rolled back since, the last update or rollback, and an update put off
// after it whose next try is still to come. running is how
// the hive names itself, "0.1.6 (abc1234, 2026-11-08T10:00:00Z)": the
// version is its first word. A name that is not a release version (a local
// or snapshot build) compares as the oldest, so it is shown every offer.
func reported(running string, recent []store.Action, now time.Time) UpdateReports {
	release, _, _ := strings.Cut(running, " ")
	cur, _ := update.ParseVersion(release)
	out := UpdateReports{LastRestart: lastRestart(recent)}
	rolledBack := map[string]bool{}
	over := false // a put off update further back is no longer the last word
	for _, a := range recent {
		var d struct {
			From, To, Offered string
			Cameras           []update.MissingCamera
			Reason            string
			NotCompared       string `json:"not_compared"`
			Until             time.Time
		}
		_ = json.Unmarshal(a.Details, &d)
		switch a.Action {
		case "update.not_rolled_back":
			over = true
			if out.Last == nil {
				out.Last = &LastUpdate{Action: a.Action, From: d.From, To: d.To, At: a.At, Reason: d.Reason}
			}
		case "update.applied", "update.rolled_back":
			over = true
			rolledBack[d.To] = rolledBack[d.To] || a.Action == "update.rolled_back"
			if out.Last == nil {
				out.Last = &LastUpdate{Action: a.Action, From: d.From, To: d.To, At: a.At, Cameras: d.Cameras, NotCompared: d.NotCompared}
			}
		case "update.put_off":
			if !over && d.Until.After(now) && newestOffer("", d.Offered, cur, nil) != "" {
				out.PutOff = &PutOffUpdate{Version: d.Offered, Reason: d.Reason, Until: d.Until}
			}
			over = true
		case "update.available":
			out.Available = newestOffer(out.Available, d.Offered, cur, rolledBack)
		case "update.needs_package":
			out.NeedsPackage = newestOffer(out.NeedsPackage, d.Offered, cur, rolledBack)
		}
	}
	return out
}

// lastRestart is the newest restart of a hive that stood still, and whether
// hive-updater has stopped restarting it since.
func lastRestart(recent []store.Action) *WatchdogRestart {
	gaveUp := false
	for _, a := range recent {
		switch a.Action {
		case "watchdog.gave_up":
			gaveUp = true
		case "watchdog.restarted":
			var d struct {
				Why, Part string
				Silent    int `json:"silent_s"`
			}
			_ = json.Unmarshal(a.Details, &d)
			return &WatchdogRestart{At: a.At, Why: d.Why, Part: d.Part, Seconds: d.Silent, GaveUp: gaveUp}
		}
	}
	return nil
}

// newestOffer keeps the offer already found, else takes offered when it is
// newer than what runs and did not roll back.
func newestOffer(found, offered string, running update.Version, rolledBack map[string]bool) string {
	if found != "" || rolledBack[offered] {
		return found
	}
	if v, err := update.ParseVersion(offered); err == nil && v.Compare(running) > 0 {
		return offered
	}
	return ""
}
