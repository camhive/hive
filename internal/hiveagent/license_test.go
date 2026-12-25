package hiveagent_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"aidanwoods.dev/go-paseto"

	"github.com/camhive/hive/internal/auth"
	"github.com/camhive/hive/internal/entitlements"
	"github.com/camhive/hive/internal/hiveagent"
	"github.com/camhive/hive/internal/protocol"
)

// personsTokens is what the cloud pushes for a Supporter plan whose analytics
// level is persons.
func personsTokens(t *testing.T, h *restartable) auth.LicenseTokens {
	t.Helper()
	set := entitlements.OnPlan(entitlements.PlanSupporter).Set
	set[entitlements.AnalyticsLevel] = entitlements.S("persons")
	toks, err := h.iss.IssueLicenseTokens(auth.License{HiveID: "hv_1", Entitlements: set, IssuedAt: *h.now, ExpiresAt: h.now.Add(auth.LicenseTTL)})
	if err != nil {
		t.Fatal(err)
	}
	return toks
}

func (h *restartable) wantLevel(level string) {
	h.t.Helper()
	if s := h.lic.State(); s != auth.LicenseValid {
		h.t.Fatalf("license %s, want valid", s)
	}
	set := h.lic.Effective()
	if got := set.Str(entitlements.AnalyticsLevel); got != level {
		h.t.Errorf("analytics.level = %s, want %s", got, level)
	}
	if n := set.Int(entitlements.HivesMax); n != 10 {
		h.t.Errorf("hives.max = %d, want Supporter's 10", n)
	}
}

func TestPersonsIsLicensedNowAndAfterARestart(t *testing.T) {
	h := newRestartable(t)
	if r := run(t, h.ag, "license.set", personsTokens(t, h)); !r.OK {
		t.Fatalf("license.set = %+v", r)
	}
	h.wantLevel("persons")
	h.restart()
	h.wantLevel("persons")
}

// A hive before token_ext stored {token} alone, or a cloud that was rolled
// back sent it: both load.
func TestALicenseStoredWithoutTokenExtStillLoads(t *testing.T) {
	h := newRestartable(t)
	old, _ := json.Marshal(map[string]string{"token": personsTokens(t, h).Token})
	if err := h.st.CloudState().Put(context.Background(), hiveagent.StateLicense, old); err != nil {
		t.Fatal(err)
	}
	h.restart()
	h.wantLevel("motion")
}

func TestATokenExtOfALaterCloudKeepsEveryReadableEntitlement(t *testing.T) {
	h := newRestartable(t)
	key := paseto.NewV4AsymmetricSecretKey()
	keys, _ := json.Marshal(map[string]any{"keys": auth.Keys{"k1": h.iss.PublicKey(), "k2": key.Public().ExportBytes()}})
	if r := run(t, h.ag, "keys.set", json.RawMessage(keys)); !r.OK {
		t.Fatalf("keys.set = %+v", r)
	}
	// The later cloud knows a level and a key this version does not.
	tok := paseto.NewToken()
	tok.SetSubject("hv_1")
	tok.SetIssuedAt(*h.now)
	tok.SetExpiration(h.now.Add(auth.LicenseTTL))
	tok.SetString("typ", "license")
	if err := tok.Set("ent", json.RawMessage(`{"hives.max":10,"analytics.level":"faces","cameras.zones":4}`)); err != nil {
		t.Fatal(err)
	}
	tok.SetFooter([]byte(`{"kid":"k2"}`))
	free := entitlements.OnPlan(entitlements.PlanFree).Set // hives.max 3
	free[entitlements.AnalyticsLevel] = entitlements.S("objects")
	token, _ := h.iss.IssueLicense(auth.License{HiveID: "hv_1", Entitlements: free, IssuedAt: *h.now, ExpiresAt: h.now.Add(auth.LicenseTTL)})
	args, _ := json.Marshal(auth.LicenseTokens{Token: token, TokenExt: tok.V4Sign(key, nil)})

	for step, apply := range map[string]func(*hiveagent.Agent){
		"license.set": func(ag *hiveagent.Agent) {
			if r := ag.Handle(context.Background(), protocol.Command{Name: "license.set", Args: args}); !r.OK {
				t.Fatalf("license.set = %+v", r)
			}
		},
		"start": func(ag *hiveagent.Agent) {
			if err := h.st.CloudState().Put(context.Background(), hiveagent.StateLicense, args); err != nil {
				t.Fatal(err)
			}
			ag.Restore(context.Background())
		},
	} {
		var logged bytes.Buffer
		h.lic.Set(auth.License{})
		apply(hiveagent.New(hiveagent.Deps{Store: h.st, Verifier: h.ver, License: h.lic, Logger: slog.New(slog.NewTextHandler(&logged, nil))}))
		h.wantLevel("objects") // token's value; hives.max is token_ext's
		for _, key := range []string{"analytics.level", "cameras.zones"} {
			if !strings.Contains(logged.String(), key) {
				t.Errorf("%s: %s is not in the log:\n%s", step, key, logged.String())
			}
		}
	}
}
