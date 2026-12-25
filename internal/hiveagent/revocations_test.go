package hiveagent_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/camhive/hive/internal/auth"
	"github.com/camhive/hive/internal/entitlements"
	"github.com/camhive/hive/internal/hiveagent"
	"github.com/camhive/hive/internal/protocol"
	"github.com/camhive/hive/internal/store"
)

// restartable is a hive whose store lives in one file, so a test can stop
// it and start it again on the same data with no cloud attached (#187).
type restartable struct {
	t    *testing.T
	path string
	iss  *auth.Issuer
	now  *time.Time

	st  *store.Store
	ver *auth.Verifier
	lic *hiveagent.Licensing
	ag  *hiveagent.Agent
}

func newRestartable(t *testing.T) *restartable {
	t.Helper()
	iss, _ := auth.NewIssuer("k1")
	now := time.Now()
	h := &restartable{t: t, path: filepath.Join(t.TempDir(), "hive.db"), iss: iss, now: &now}
	h.start()
	keys, _ := json.Marshal(map[string]any{"keys": auth.Keys{"k1": iss.PublicKey()}})
	if r := run(t, h.ag, "keys.set", json.RawMessage(keys)); !r.OK {
		t.Fatalf("keys.set = %+v", r)
	}
	good, _ := iss.IssueLicense(auth.License{HiveID: "hv_1", Entitlements: entitlements.OnPlan(entitlements.PlanSupporter).Set, IssuedAt: now, ExpiresAt: now.Add(auth.LicenseTTL)})
	if r := run(t, h.ag, "license.set", map[string]string{"token": good}); !r.OK {
		t.Fatalf("license.set = %+v", r)
	}
	return h
}

// start opens the store and builds the verifier and the agent the way the
// hive's start-up does: keys from the store, then the agent's Restore.
func (h *restartable) start() {
	h.t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, h.path, bytes.Repeat([]byte{3}, 32))
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = st.Close() })
	clock := func() time.Time { return *h.now }
	keys, _ := hiveagent.LoadKeys(ctx, st)
	h.st, h.lic = st, hiveagent.NewLicensing(clock)
	h.ver = auth.NewVerifier("hv_1", keys, auth.WithLicenseValid(h.lic.Usable), auth.WithNow(clock))
	h.ag = hiveagent.New(hiveagent.Deps{Store: st, Verifier: h.ver, License: h.lic, Version: "t", Now: clock})
	h.ag.Restore(ctx)
}

func (h *restartable) restart() {
	h.t.Helper()
	_ = h.st.Close()
	h.start()
}

// offlineToken is an owner's 7-day LAN token of session sid.
func (h *restartable) offlineToken(sid string) string {
	h.t.Helper()
	tok, err := h.iss.Issue(auth.Claims{Account: "acc_1", HiveID: "hv_1", SessionID: sid, Cameras: []string{"*"}, Role: auth.RoleOwner, Offline: true,
		IssuedAt: *h.now, Expiry: h.now.Add(auth.MaxOfflineTTL)})
	if err != nil {
		h.t.Fatal(err)
	}
	return tok
}

func TestARevokedOfflineTokenStaysRefusedAfterARestartWithoutTheCloud(t *testing.T) {
	h := newRestartable(t)
	lost, kept := h.offlineToken("sid_lost_laptop"), h.offlineToken("sid_phone")
	if r := run(t, h.ag, "session.revoke", map[string]any{"session_id": "sid_lost_laptop", "until": h.now.Add(auth.MaxOfflineTTL)}); !r.OK {
		t.Fatalf("revoke = %+v", r)
	}

	h.restart() // an update or a power cut (the revocation was on disk before the hive answered); the internet is down, no cloud command arrives

	if _, err := h.ver.Verify(lost); !errors.Is(err, auth.ErrRevoked) {
		t.Fatalf("revoked offline token after restart: %v, want ErrRevoked", err)
	}
	if _, err := h.ver.Verify(kept); err != nil {
		t.Fatalf("the other session's offline token must still work on the LAN: %v", err)
	}
}

func TestARevocationIsForgottenAtItsUntilAlsoInTheStoredCopy(t *testing.T) {
	h := newRestartable(t)
	short := h.offlineToken("sid_short")
	if r := run(t, h.ag, "session.revoke", map[string]any{"session_id": "sid_short", "until": h.now.Add(time.Hour)}); !r.OK {
		t.Fatalf("revoke = %+v", r)
	}
	*h.now = h.now.Add(2 * time.Hour)
	if r := run(t, h.ag, "session.revoke", map[string]any{"session_id": "sid_long", "until": h.now.Add(auth.MaxOfflineTTL)}); !r.OK {
		t.Fatalf("revoke = %+v", r)
	}
	h.restart()
	// Past its until the entry refuses nothing, so the token is judged on
	// its own again (the cloud sets until to the session's expiry, so in
	// practice the token has expired by then too).
	if _, err := h.ver.Verify(short); err != nil {
		t.Fatalf("a revocation past its until must refuse nothing: %v", err)
	}
	if n := storedRevocations(t, h.st); n != 2 {
		t.Fatalf("stored revocations = %d, want both while within the slack", n)
	}
	*h.now = h.now.Add(time.Hour + auth.RevocationSlack)
	if r := run(t, h.ag, "session.revoke", map[string]any{"session_id": "sid_next", "until": h.now.Add(time.Hour)}); !r.OK {
		t.Fatalf("revoke = %+v", r)
	}
	if n := storedRevocations(t, h.st); n != 2 {
		t.Fatalf("stored revocations = %d, want sid_long and sid_next: sid_short is past its until plus the slack", n)
	}
}

// M6 of the #187 review: a hive clock that is hours ahead (a time zone
// taken for UTC, an RTC in local time: at most 26 hours) and is then
// corrected loses no revocation for good, of an online session (kept 15
// minutes) or of an offline one past its until.
func TestAClockThatIsHoursAheadAndCorrectedLosesNoRevocation(t *testing.T) {
	for _, c := range []struct {
		name    string
		offline bool
		ttl     time.Duration
	}{{"online", false, auth.MaxOnlineTTL}, {"offline", true, auth.MaxOfflineTTL}} {
		t.Run(c.name, func(t *testing.T) {
			h := newRestartable(t)
			start := *h.now
			tok, err := h.iss.Issue(auth.Claims{Account: "acc_1", HiveID: "hv_1", SessionID: "sid_revoked", Cameras: []string{"*"}, Role: auth.RoleOwner,
				Offline: c.offline, IssuedAt: start, Expiry: start.Add(c.ttl)})
			if err != nil {
				t.Fatal(err)
			}
			if r := run(t, h.ag, "session.revoke", map[string]any{"session_id": "sid_revoked", "until": start.Add(c.ttl)}); !r.OK {
				t.Fatalf("revoke = %+v", r)
			}
			*h.now = start.Add(c.ttl + 26*time.Hour) // 26 hours past its until: another revocation arrives and prunes
			if r := run(t, h.ag, "session.revoke", map[string]any{"session_id": "sid_other", "until": h.now.Add(time.Hour)}); !r.OK {
				t.Fatalf("revoke = %+v", r)
			}
			*h.now = start.Add(time.Minute) // corrected
			h.restart()
			if _, err := h.ver.Verify(tok); !errors.Is(err, auth.ErrRevoked) {
				t.Fatalf("after the clock came back and a restart: %v, want ErrRevoked", err)
			}
		})
	}
}

// N4 of the #187 review: a revocation the hive cannot store still refuses
// the session at once, answers internal (so the cloud's Sync repeats it)
// and is stored by the next attempt.
func TestARevocationThatCannotBeStoredIsRefusedAndStoredLater(t *testing.T) {
	h := newRestartable(t)
	tok := h.offlineToken("sid_lost_laptop")
	args := map[string]any{"session_id": "sid_lost_laptop", "until": h.now.Add(auth.MaxOfflineTTL)}
	_ = h.st.Close() // the disk went away under the hive
	if r := run(t, h.ag, "session.revoke", args); r.OK || r.Error != protocol.ErrCodeInternal {
		t.Fatalf("revoke without a store = %+v, want internal", r)
	}
	if _, err := h.ver.Verify(tok); !errors.Is(err, auth.ErrRevoked) {
		t.Fatalf("refused in memory: %v", err)
	}
	h.restart() // the disk is back; the hive learnt nothing from it
	if r := run(t, h.ag, "session.revoke", args); !r.OK {
		t.Fatalf("repeat = %+v", r)
	}
	if n := storedRevocations(t, h.st); n != 1 {
		t.Fatalf("stored revocations = %d after the repeat", n)
	}
}

func TestUnreadableStoredRevocationsHoldBackTheStoredLicense(t *testing.T) {
	h := newRestartable(t)
	tok := h.offlineToken("sid_any")
	h.restart()
	if _, err := h.ver.Verify(tok); err != nil {
		t.Fatalf("no revocations stored (a hive upgraded from v0.1.11): the license is restored and the token works: %v", err)
	}

	if err := h.st.CloudState().Put(context.Background(), hiveagent.StateRevocations, json.RawMessage(`{"sessions":"not a list"}`)); err != nil {
		t.Fatal(err)
	}
	h.restart()
	// The hive cannot tell which offline tokens were revoked, so it accepts
	// none until the cloud has sent the revocations and a fresh license.
	if _, err := h.ver.Verify(tok); !errors.Is(err, auth.ErrLicense) {
		t.Fatalf("offline token with unreadable revocations: %v, want ErrLicense", err)
	}
	if h.lic.Effective().Int(entitlements.HivesMax) != 3 {
		t.Fatal("meanwhile the plan's local features are the Free seed's")
	}

	// M4 of the second review: a revocation that arrives first (a Sync's
	// first command) holds in memory but does not make the stored copy
	// good: a restart without the cloud still withholds the license, so an
	// offline token revoked in the cloud but not yet re-sent stays refused.
	other := h.offlineToken("sid_not_resent_yet")
	if r := run(t, h.ag, "session.revoke", map[string]any{"session_id": "sid_first", "until": h.now.Add(auth.MaxOfflineTTL)}); !r.OK {
		t.Fatalf("revoke = %+v", r)
	}
	h.restart()
	if _, err := h.ver.Verify(other); !errors.Is(err, auth.ErrLicense) {
		t.Fatalf("after a partial Sync and a restart: %v, want ErrLicense", err)
	}

	// M3 of the #187 review: the cloud's next license.set (sent after every
	// revocation) repairs the stored copy, so the next start without the
	// cloud restores the license again.
	good, _ := h.iss.IssueLicense(auth.License{HiveID: "hv_1", Entitlements: entitlements.OnPlan(entitlements.PlanSupporter).Set, IssuedAt: *h.now, ExpiresAt: h.now.Add(auth.LicenseTTL)})
	if r := run(t, h.ag, "license.set", map[string]string{"token": good}); !r.OK {
		t.Fatalf("license.set = %+v", r)
	}
	if n := storedRevocations(t, h.st); n != 0 {
		t.Fatalf("repaired copy holds %d revocations, want the hive's (none since the last restart)", n)
	}
	h.restart()
	if _, err := h.ver.Verify(tok); err != nil {
		t.Fatalf("after the repair the license is restored at start: %v", err)
	}
}

func storedRevocations(t *testing.T, st *store.Store) int {
	t.Helper()
	raw, _, err := st.CloudState().Get(context.Background(), hiveagent.StateRevocations)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Sessions []json.RawMessage `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return len(doc.Sessions)
}
