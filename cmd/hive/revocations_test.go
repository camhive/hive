package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/camhive/hive/internal/auth"
	"github.com/camhive/hive/internal/entitlements"
	"github.com/camhive/hive/internal/hiveagent"
	"github.com/camhive/hive/internal/hiveconfig"
	"github.com/camhive/hive/internal/protocol"
	"github.com/camhive/hive/internal/store"
)

// #187: an assembled hive refuses a session revoked before it stopped,
// with no cloud attached, through the API that serves the LAN and relay.
func TestAnAssembledHiveRefusesARevokedOfflineTokenWithoutTheCloud(t *testing.T) {
	ctx := context.Background()
	paths := hiveconfig.DefaultPaths().WithDataDir(t.TempDir())
	cfg, _, err := hiveconfig.Load(paths)
	if err != nil {
		t.Fatal(err)
	}
	key, _, err := hiveconfig.LoadOrCreateKey(paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ArchiveDir, 0o750); err != nil {
		t.Fatal(err)
	}
	iss, _ := auth.NewIssuer("k1")
	now := time.Now()

	// The run before: the cloud pushed keys and a license and revoked a session.
	storeKey, err := hiveconfig.StoreKey(key)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, paths.DB, storeKey)
	if err != nil {
		t.Fatal(err)
	}
	before := hiveagent.New(hiveagent.Deps{Store: st, Verifier: auth.NewVerifier("hv_test", nil), License: hiveagent.NewLicensing(nil)})
	keys, _ := json.Marshal(map[string]any{"keys": auth.Keys{"k1": iss.PublicKey()}})
	lic, _ := iss.IssueLicense(auth.License{HiveID: "hv_test", Entitlements: entitlements.OnPlan(entitlements.PlanSupporter).Set, IssuedAt: now, ExpiresAt: now.Add(auth.LicenseTTL)})
	licArgs, _ := json.Marshal(map[string]string{"token": lic})
	revArgs, _ := json.Marshal(map[string]any{"session_id": "ses_lost_laptop", "until": now.Add(auth.MaxOfflineTTL)})
	for _, c := range []protocol.Command{{Name: "keys.set", Args: keys}, {Name: "license.set", Args: licArgs}, {Name: "session.revoke", Args: revArgs}} {
		if r := before.Handle(ctx, c); !r.OK {
			t.Fatalf("%s = %+v", c.Name, r)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	parts, err := assemble(ctx, cfg, paths, key, "hv_test", "0.1.12", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer parts.close()
	get := func(sid string) int {
		t.Helper()
		tok, err := iss.Issue(auth.Claims{Account: "acc_owner", HiveID: "hv_test", SessionID: sid, Cameras: []string{"*"}, Role: auth.RoleOwner, Offline: true,
			IssuedAt: now, Expiry: now.Add(auth.MaxOfflineTTL)})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "/v0/cameras", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		parts.handler.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := get("ses_phone"); code != http.StatusOK {
		t.Fatalf("another session's offline token = %d, want 200 (keys and license restored)", code)
	}
	if code := get("ses_lost_laptop"); code != http.StatusUnauthorized {
		t.Fatalf("revoked offline token = %d, want 401", code)
	}
}
