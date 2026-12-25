package entitlements_test

import (
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"testing"

	ent "github.com/camhive/hive/internal/entitlements"
)

func TestPersonsSitsBetweenMotionAndObjects(t *testing.T) {
	s := ent.Set{ent.AnalyticsLevel: ent.S("persons")}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	if !s.AtLeast(ent.AnalyticsLevel, "motion") || !s.AtLeast(ent.AnalyticsLevel, "persons") || s.AtLeast(ent.AnalyticsLevel, "objects") {
		t.Fatal("want motion < persons < objects")
	}
}

// Every seed value is one all hives read (#197): full is in the frozen list,
// so the license of a Free account keeps it in both tokens (ADR-0028).
func TestTheSeedsSayFullAndEveryHiveReadsIt(t *testing.T) {
	for _, p := range ent.Plans() {
		if got := p.Entitlements.Frozen().Str(ent.AnalyticsLevel); got != "full" {
			t.Errorf("%s = %s, want full", p.ID, got)
		}
	}
}

func TestFrozenMapsDownToWhatEveryHiveKnows(t *testing.T) {
	for in, want := range map[string]string{"motion": "motion", "persons": "motion", "objects": "objects", "full": "full"} {
		if got := (ent.Set{ent.AnalyticsLevel: ent.S(in)}).Frozen(); !maps.Equal(got, ent.Set{ent.AnalyticsLevel: ent.S(want)}) {
			t.Errorf("%s → %v, want %s", in, got, want)
		}
	}
	// What a hive has no word for is left out: it applies its own default.
	in := ent.Set{"cameras.zones": ent.I(4), ent.RemoteQuality: ent.S("ultra"), ent.HivesMax: ent.I(3)}
	before := maps.Clone(in)
	if got := in.Frozen(); !maps.Equal(got, ent.Set{ent.HivesMax: ent.I(3)}) {
		t.Errorf("got %v, want only hives.max", got)
	}
	if !maps.Equal(in, before) {
		t.Errorf("Frozen changed its receiver: %v", in)
	}
	// The seeds hold nothing newer, so they go through whole.
	for _, p := range ent.Plans() {
		if got := p.Entitlements.Frozen(); !maps.Equal(got, p.Entitlements) {
			t.Errorf("%s: %v, want it unchanged", p.ID, got)
		}
	}
}

func TestDecodeOverKeepsEveryReadableKey(t *testing.T) {
	base := ent.Set{ent.AnalyticsLevel: ent.S("objects"), ent.HivesMax: ent.I(1), ent.SharesMax: ent.I(7), ent.PTZEnabled: ent.B(false)}
	kept := maps.Clone(base)
	raw := `{"hives.max":10,"ptz.enabled":true,"remote.quality":"full","analytics.level":"faces","shares.max":-9,"export.max_minutes":"long","cameras.zones":{"n":4}}`
	got, skipped, err := ent.DecodeOver([]byte(raw), base)
	if err != nil {
		t.Fatal(err)
	}
	want := ent.Set{
		ent.HivesMax: ent.I(10), ent.PTZEnabled: ent.B(true), ent.RemoteQuality: ent.S("full"), // read
		ent.AnalyticsLevel: ent.S("objects"), ent.SharesMax: ent.I(7), // unreadable: the base's value
		// export.max_minutes: unreadable and not in the base, so its default applies.
	}
	if !maps.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if !maps.Equal(base, kept) {
		t.Errorf("DecodeOver changed the base: %v", base)
	}
	wantSkipped := []struct {
		key ent.Key
		err error
	}{{ent.AnalyticsLevel, ent.ErrBadValue}, {"cameras.zones", ent.ErrUnknownKey}, {ent.ExportMaxMinutes, ent.ErrBadValue}, {ent.SharesMax, ent.ErrBadValue}}
	if len(skipped) != len(wantSkipped) {
		t.Fatalf("skipped = %v", skipped)
	}
	for i, w := range wantSkipped {
		if skipped[i].Key != w.key || !errors.Is(skipped[i].Err, w.err) {
			t.Errorf("skipped[%d] = %+v, want %s: %v", i, skipped[i], w.key, w.err)
		}
	}
}

func TestDecodeOverOfAWholeSetSkipsNothing(t *testing.T) {
	supporter := ent.OnPlan(ent.PlanSupporter).Set
	raw, err := json.Marshal(supporter)
	if err != nil {
		t.Fatal(err)
	}
	got, skipped, err := ent.DecodeOver(raw, ent.OnPlan(ent.PlanFree).Set)
	if err != nil || len(skipped) != 0 || !maps.Equal(got, supporter) {
		t.Fatalf("got %v skipped %v err %v", got, skipped, err)
	}
}

func TestDecodeOverRefusesWhatIsNoSet(t *testing.T) {
	for _, raw := range []string{`[1]`, `"x"`, `null`, `{`} {
		if _, _, err := ent.DecodeOver([]byte(raw), ent.Set{}); err == nil {
			t.Errorf("%s must fail", raw)
		}
	}
}

// The skipped keys are logged: a huge key or value must not flood the log.
func TestWhatIsSkippedIsNamedShortly(t *testing.T) {
	huge := strings.Repeat("x", 100_000)
	_, skipped, err := ent.DecodeOver([]byte(`{"analytics.level":"`+huge+`","`+huge+`":1,"shares.max":["`+huge+`"]}`), ent.Set{})
	if err != nil || len(skipped) != 3 {
		t.Fatalf("%d skipped, err %v", len(skipped), err)
	}
	for _, s := range skipped {
		if n := len(s.Err.Error()); n > 200 {
			t.Errorf("a note of %d bytes", n)
		}
	}
	if msg := skipped[0].Err.Error(); !strings.Contains(msg, "analytics.level=xxx") {
		t.Errorf("%q does not name the key and the start of its value", msg)
	}
}
