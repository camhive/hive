package entitlements

import (
	"slices"
	"testing"
)

// A frozen key that leaves the registry leaves `token` too, and hives up to
// v0.1.12 would apply their own, permissive default for it.
func TestEveryFrozenKeyAndValueIsStillInTheRegistry(t *testing.T) {
	for k, known := range frozen {
		d, ok := defs[k]
		if !ok {
			t.Errorf("%s is no longer in the registry", k)
			continue
		}
		if (d.Type == Enum) != (len(known) > 0) {
			t.Errorf("%s was retyped", k)
		}
		for _, v := range known {
			if !slices.Contains(d.Enum, v) {
				t.Errorf("%s=%s is no longer in the registry", k, v)
			}
		}
	}
}
