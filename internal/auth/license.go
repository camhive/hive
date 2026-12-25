package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"aidanwoods.dev/go-paseto"

	"github.com/camhive/hive/internal/entitlements"
)

// License is the cloud's signed statement of what a hive may do locally
// (ADR-0006): the owner's effective entitlements with a short lifetime,
// refreshed on every connection. Signed with the access-token keys, so the
// hive verifies it with the key set it already holds.
type License struct {
	HiveID       string
	Entitlements entitlements.Set
	IssuedAt     time.Time
	ExpiresAt    time.Time
}

// License lifetimes (docs/PLAN.md §11.3).
const (
	LicenseTTL   = 7 * 24 * time.Hour  // refreshed on every connection
	LicenseGrace = 30 * 24 * time.Hour // after expiry: still enforced as valid, with a warning
)

// LicenseState is where a license is in its life.
type LicenseState string

// States.
const (
	LicenseValid   LicenseState = "valid"
	LicenseGraceOn LicenseState = "grace"
	LicenseExpired LicenseState = "expired"
	LicenseNone    LicenseState = "none"
)

// State classifies the license at t.
func (l License) State(t time.Time) LicenseState {
	switch {
	case l.HiveID == "":
		return LicenseNone
	case t.Before(l.ExpiresAt):
		return LicenseValid
	case t.Before(l.ExpiresAt.Add(LicenseGrace)):
		return LicenseGraceOn
	default:
		return LicenseExpired
	}
}

// Effective returns the entitlements to enforce at t: the licensed set
// while valid or in grace, the Free seed afterwards (it has every local
// feature; recording and the owner's LAN access never depend on this).
func (l License) Effective(t time.Time) entitlements.Set {
	if s := l.State(t); s == LicenseValid || s == LicenseGraceOn {
		return l.Entitlements
	}
	return entitlements.OnPlan(entitlements.PlanFree).Set
}

// Usable reports whether offline tokens may be accepted (valid or grace).
func (l License) Usable(t time.Time) bool {
	s := l.State(t)
	return s == LicenseValid || s == LicenseGraceOn
}

// ErrInvalidLicense wraps every license verification failure.
var ErrInvalidLicense = errors.New("auth: invalid license")

// IssueLicense signs a license.
func (i *Issuer) IssueLicense(l License) (string, error) {
	if l.HiveID == "" || len(l.Entitlements) == 0 || !l.ExpiresAt.After(l.IssuedAt) {
		return "", fmt.Errorf("%w: hive, entitlements and a lifetime are required", ErrInvalidLicense)
	}
	if err := l.Entitlements.Validate(); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidLicense, err)
	}
	tok := paseto.NewToken()
	tok.SetSubject(l.HiveID)
	tok.SetIssuedAt(l.IssuedAt)
	tok.SetNotBefore(l.IssuedAt)
	tok.SetExpiration(l.ExpiresAt)
	tok.SetString("typ", "license")
	raw, _ := json.Marshal(l.Entitlements)
	if err := tok.Set("ent", json.RawMessage(raw)); err != nil {
		return "", err
	}
	footer, _ := json.Marshal(map[string]string{"kid": i.kid})
	tok.SetFooter(footer)
	return tok.V4Sign(i.key, nil), nil
}

// LicenseTokens are the arguments of license.set: one license, signed
// twice (ADR-0025, decision 6, "Rollout"). Any hive can come to run an
// older version than the one its license was signed for, and versions up to
// v0.1.12 refuse a license over one key or value they do not know. So Token
// carries only what every version reads (entitlements.Set.Frozen), and
// TokenExt the full set, which this version reads key by key.
type LicenseTokens struct {
	Token    string `json:"token"`
	TokenExt string `json:"token_ext,omitempty"` // none from a cloud before #197
}

// IssueLicenseTokens signs l for every hive version.
func (i *Issuer) IssueLicenseTokens(l License) (LicenseTokens, error) {
	ext, err := i.IssueLicense(l)
	if err != nil {
		return LicenseTokens{}, err
	}
	l.Entitlements = l.Entitlements.Frozen()
	token, err := i.IssueLicense(l)
	if err != nil {
		return LicenseTokens{}, err
	}
	return LicenseTokens{Token: token, TokenExt: ext}, nil
}

// VerifyLicenseTokens returns the license of a pair. Token must verify, or
// no other version could read what the hive stores. TokenExt is the
// license when it verifies and is of the same issue as Token; a value in it this version cannot read is taken
// from Token and an unknown key is ignored. Without a usable TokenExt the
// license is Token's. The notes say what was passed over, for the log.
func (v *Verifier) VerifyLicenseTokens(t LicenseTokens) (l License, notes []error, err error) {
	base, err := v.VerifyLicense(t.Token)
	if err != nil || t.TokenExt == "" {
		return base, nil, err
	}
	ext, raw, err := v.parseLicense(t.TokenExt)
	if err != nil {
		return base, []error{fmt.Errorf("token_ext not used: %w", err)}, nil
	}
	if !ext.IssuedAt.Equal(base.IssuedAt) || !ext.ExpiresAt.Equal(base.ExpiresAt) {
		return base, []error{errors.New("token_ext not used: not of the same issue as token")}, nil
	}
	set, skipped, err := entitlements.DecodeOver(raw, base.Entitlements)
	if err != nil {
		return base, []error{fmt.Errorf("token_ext not used: %w: %w", ErrInvalidLicense, err)}, nil
	}
	ext.Entitlements = set
	for _, s := range skipped {
		notes = append(notes, fmt.Errorf("token_ext: %w", s.Err))
	}
	return ext, notes, nil
}

// VerifyLicense checks the signature and that the license names this
// hive, and reads its entitlements strictly; expiry is not checked here
// (State does, with grace) so a stored license can still be classified
// after it ran out.
func (v *Verifier) VerifyLicense(token string) (License, error) {
	l, raw, err := v.parseLicense(token)
	if err != nil {
		return License{}, err
	}
	if err := json.Unmarshal(raw, &l.Entitlements); err != nil {
		return License{}, fmt.Errorf("%w: %w", ErrInvalidLicense, err)
	}
	return l, nil
}

// parseLicense verifies a license token and returns it with its
// entitlements still undecoded.
func (v *Verifier) parseLicense(token string) (License, json.RawMessage, error) {
	refuse := func(err error) (License, json.RawMessage, error) {
		return License{}, nil, fmt.Errorf("%w: %w", ErrInvalidLicense, err)
	}
	tok, err := v.parseSigned(token)
	if err != nil {
		return refuse(err)
	}
	if typ, err := tok.GetString("typ"); err != nil || typ != "license" {
		return refuse(errors.New("not a license"))
	}
	var l License
	if l.HiveID, err = tok.GetSubject(); err != nil || l.HiveID != v.hiveID {
		return refuse(errors.New("license is for another hive"))
	}
	if l.IssuedAt, err = tok.GetIssuedAt(); err != nil {
		return refuse(errors.New("iat"))
	}
	if l.ExpiresAt, err = tok.GetExpiration(); err != nil {
		return refuse(errors.New("exp"))
	}
	var raw json.RawMessage
	if err := tok.Get("ent", &raw); err != nil {
		return refuse(errors.New("ent"))
	}
	return l, raw, nil
}

// parseSigned checks a token's signature against the keys the hive holds.
func (v *Verifier) parseSigned(token string) (*paseto.Token, error) {
	kid, err := footerKeyID(token)
	if err != nil {
		return nil, err
	}
	v.mu.RLock()
	pub, ok := v.keys[kid]
	v.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown key id %q", kid)
	}
	key, err := paseto.NewV4AsymmetricPublicKeyFromBytes(pub)
	if err != nil {
		return nil, err
	}
	return paseto.NewParserWithoutExpiryCheck().ParseV4Public(key, token, nil)
}
