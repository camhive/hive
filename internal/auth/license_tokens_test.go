package auth_test

import (
	"encoding/json"
	"errors"
	"maps"
	"testing"
	"time"

	"aidanwoods.dev/go-paseto"

	"github.com/camhive/hive/internal/auth"
	"github.com/camhive/hive/internal/entitlements"
)

// personsLicense is a Supporter license whose analytics level is persons.
func personsLicense() auth.License {
	set := entitlements.OnPlan(entitlements.PlanSupporter).Set
	set[entitlements.AnalyticsLevel] = entitlements.S("persons")
	return auth.License{HiveID: "hv_1", Entitlements: set, IssuedAt: t0, ExpiresAt: t0.Add(auth.LicenseTTL)}
}

// newerExt signs a license as a later cloud would: ent holds whatever that
// cloud's registry knows, which IssueLicense here would refuse.
func newerExt(t *testing.T, ent string) (token string, pub auth.Keys) {
	t.Helper()
	key := paseto.NewV4AsymmetricSecretKey()
	tok := paseto.NewToken()
	tok.SetSubject("hv_1")
	tok.SetIssuedAt(t0)
	tok.SetNotBefore(t0)
	tok.SetExpiration(t0.Add(auth.LicenseTTL))
	tok.SetString("typ", "license")
	if err := tok.Set("ent", json.RawMessage(ent)); err != nil {
		t.Fatal(err)
	}
	tok.SetFooter([]byte(`{"kid":"k2"}`))
	return tok.V4Sign(key, nil), auth.Keys{"k2": key.Public().ExportBytes()}
}

func TestLicenseTokensCarryTheSameLicenseTwice(t *testing.T) {
	iss, ver := newPair(t)
	lic := personsLicense()
	toks, err := iss.IssueLicenseTokens(lic)
	if err != nil {
		t.Fatal(err)
	}
	// What a hive before token_ext reads: motion, all else alike.
	old, err := ver.VerifyLicense(toks.Token)
	if err != nil {
		t.Fatal(err)
	}
	if want := lic.Entitlements.Frozen(); !maps.Equal(old.Entitlements, want) || old.Entitlements.Str(entitlements.AnalyticsLevel) != "motion" {
		t.Errorf("token = %v, want %v", old.Entitlements, want)
	}
	ext, err := ver.VerifyLicense(toks.TokenExt)
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(ext.Entitlements, lic.Entitlements) {
		t.Errorf("token_ext = %v, want the full set", ext.Entitlements)
	}
	for name, l := range map[string]auth.License{"token": old, "token_ext": ext} {
		if l.HiveID != lic.HiveID || !l.IssuedAt.Equal(lic.IssuedAt) || !l.ExpiresAt.Equal(lic.ExpiresAt) {
			t.Errorf("%s: %s %s–%s, want the license's own", name, l.HiveID, l.IssuedAt, l.ExpiresAt)
		}
	}
	// What this version reads.
	got, notes, err := ver.VerifyLicenseTokens(toks)
	if err != nil || len(notes) != 0 {
		t.Fatalf("notes %v err %v", notes, err)
	}
	if !maps.Equal(got.Entitlements, lic.Entitlements) || got.HiveID != "hv_1" || !got.ExpiresAt.Equal(lic.ExpiresAt) {
		t.Errorf("got %+v, want the full license", got)
	}
}

func TestIssueLicenseTokensRefusesWhatIssueLicenseRefuses(t *testing.T) {
	iss, _ := newPair(t)
	lic := personsLicense()
	lic.Entitlements["nope"] = entitlements.I(1) // Frozen drops it, token_ext must not hide it
	if toks, err := iss.IssueLicenseTokens(lic); !errors.Is(err, auth.ErrInvalidLicense) || toks != (auth.LicenseTokens{}) {
		t.Fatalf("toks %+v err %v", toks, err)
	}
	if toks, err := iss.IssueLicenseTokens(auth.License{HiveID: "hv_1"}); !errors.Is(err, auth.ErrInvalidLicense) || toks != (auth.LicenseTokens{}) {
		t.Fatalf("empty license: toks %+v err %v", toks, err)
	}
}

func TestTokenExtWithKeysOfALaterVersionKeepsTheRest(t *testing.T) {
	iss, _ := newPair(t)
	base := personsLicense()
	base.Entitlements[entitlements.AnalyticsLevel] = entitlements.S("objects") // the cloud's mapping of "faces"
	base.Entitlements[entitlements.HivesMax] = entitlements.I(1)
	token, err := iss.IssueLicense(base)
	if err != nil {
		t.Fatal(err)
	}
	ext, keys := newerExt(t, `{"analytics.level":"faces","cameras.zones":4,"hives.max":10,"remote.quality":"full"}`)
	keys["k1"] = iss.PublicKey()
	ver := auth.NewVerifier("hv_1", keys)
	got, notes, err := ver.VerifyLicenseTokens(auth.LicenseTokens{Token: token, TokenExt: ext})
	if err != nil {
		t.Fatal(err)
	}
	if lvl := got.Entitlements.Str(entitlements.AnalyticsLevel); lvl != "objects" {
		t.Errorf("unreadable level = %s, want token's objects", lvl)
	}
	if n := got.Entitlements.Int(entitlements.HivesMax); n != 10 {
		t.Errorf("hives.max = %d, want token_ext's 10", n)
	}
	if err := got.Entitlements.Validate(); err != nil {
		t.Errorf("a key this version does not know got in: %v", err)
	}
	if len(notes) != 2 || !errors.Is(notes[0], entitlements.ErrBadValue) || !errors.Is(notes[1], entitlements.ErrUnknownKey) {
		t.Errorf("notes = %v, want the unreadable value and the unknown key", notes)
	}
}

func TestAnUnusableTokenExtFallsBackToToken(t *testing.T) {
	iss, ver := newPair(t)
	lic := personsLicense()
	toks, err := iss.IssueLicenseTokens(lic)
	if err != nil {
		t.Fatal(err)
	}
	other, _ := auth.NewIssuer("k1")
	forged, _ := other.IssueLicense(lic)
	foreignLic := lic
	foreignLic.HiveID = "hv_2"
	foreign, _ := iss.IssueLicense(foreignLic)
	access, _ := iss.Issue(claims())
	noSet, keys := newerExt(t, `[1]`)
	keys["k1"] = iss.PublicKey()
	verBoth := auth.NewVerifier("hv_1", keys)
	for name, c := range map[string]struct {
		ver   *auth.Verifier
		ext   string
		notes int
	}{
		"absent (an older cloud)": {ver, "", 0},
		"garbage":                 {ver, "garbage", 1},
		"forged":                  {ver, forged, 1},
		"another hive's":          {ver, foreign, 1},
		"an access token":         {ver, access, 1},
		"entitlements no object":  {verBoth, noSet, 1},
	} {
		got, notes, err := c.ver.VerifyLicenseTokens(auth.LicenseTokens{Token: toks.Token, TokenExt: c.ext})
		if err != nil || len(notes) != c.notes {
			t.Errorf("%s: notes %v err %v", name, notes, err)
			continue
		}
		if got.HiveID != "hv_1" || !maps.Equal(got.Entitlements, lic.Entitlements.Frozen()) || !got.ExpiresAt.Equal(lic.ExpiresAt) {
			t.Errorf("%s: got %+v, want token's license", name, got)
		}
	}
}

// token is what every other version reads, so a pair without a good one is
// refused even when token_ext verifies.
func TestTokenMustVerify(t *testing.T) {
	iss, ver := newPair(t)
	toks, err := iss.IssueLicenseTokens(personsLicense())
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "garbage"} {
		if _, _, err := ver.VerifyLicenseTokens(auth.LicenseTokens{Token: bad, TokenExt: toks.TokenExt}); !errors.Is(err, auth.ErrInvalidLicense) {
			t.Errorf("token %q: %v, want refused", bad, err)
		}
	}
}

// Both tokens are one license, issued and expiring together. A token_ext
// of another issue (a store edited by hand) is not used: a stale one would
// end the license while token is still valid.
func TestATokenExtOfAnotherIssueIsNotUsed(t *testing.T) {
	iss, ver := newPair(t)
	fresh := personsLicense()
	fresh.IssuedAt, fresh.ExpiresAt = t0.Add(40*24*time.Hour), t0.Add(40*24*time.Hour+auth.LicenseTTL)
	fresh.Entitlements = entitlements.OnPlan(entitlements.PlanFree).Set
	token, err := iss.IssueLicense(fresh)
	if err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*auth.License){
		"stale":              func(l *auth.License) { l.IssuedAt, l.ExpiresAt = t0, t0.Add(auth.LicenseTTL) },
		"another issue time": func(l *auth.License) { l.IssuedAt = l.IssuedAt.Add(-time.Hour) },
		"another expiry":     func(l *auth.License) { l.ExpiresAt = l.ExpiresAt.Add(time.Hour) },
	} {
		other := personsLicense()
		other.IssuedAt, other.ExpiresAt = fresh.IssuedAt, fresh.ExpiresAt
		change(&other)
		ext, err := iss.IssueLicense(other)
		if err != nil {
			t.Fatal(err)
		}
		got, notes, err := ver.VerifyLicenseTokens(auth.LicenseTokens{Token: token, TokenExt: ext})
		if err != nil || len(notes) != 1 {
			t.Errorf("%s: notes %v err %v, want one note", name, notes, err)
		}
		if !maps.Equal(got.Entitlements, fresh.Entitlements) || !got.IssuedAt.Equal(fresh.IssuedAt) || !got.ExpiresAt.Equal(fresh.ExpiresAt) {
			t.Errorf("%s: got %+v, want token's license", name, got)
		}
	}
}
