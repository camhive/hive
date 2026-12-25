package capability_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/camhive/hive/internal/capability"
)

// everything holds: what a build can declare at most.
func everything(string) bool { return true }

// ADR-0025 decision 4: a Capability that depends on something this Hive may
// lack is declared only while its condition holds; the others always are.
func TestAConditionalCapabilityIsDeclaredOnlyWhileItHolds(t *testing.T) {
	static := capability.Names(nil)
	if slices.Contains(static, capability.AnalyticsObjects) || !slices.Contains(static, "motion") {
		t.Fatalf("with nothing known to hold: %v", static)
	}
	if got := capability.Names(func(string) bool { return false }); !slices.Equal(got, static) {
		t.Fatalf("while it does not hold: %v", got)
	}
	var asked []string
	got := capability.Names(func(name string) bool { asked = append(asked, name); return true })
	if !slices.Equal(asked, []string{capability.AnalyticsObjects}) || len(got) != len(static)+1 || !slices.Contains(got, "analytics.objects") {
		t.Fatalf("while it holds: %v (asked for %v)", got, asked)
	}
}

// Every endpoint a Capability names is in api/hive-openapi.yaml (and the
// hiveapp contract test proves the mux serves every documented one), so
// the list cannot claim what the API does not serve (ADR-0022).
func TestEveryCapabilityMapsToDocumentedEndpoints(t *testing.T) {
	doc, err := openapi3.NewLoader().LoadFromFile(filepath.Join("..", "..", "api", "hive-openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range capability.All() {
		if len(c.Endpoints) == 0 {
			t.Errorf("%s names no endpoint", c.Name)
		}
		for _, e := range c.Endpoints {
			method, path, ok := strings.Cut(e, " ")
			item := doc.Paths.Find(path)
			if !ok || item == nil || item.GetOperation(method) == nil {
				t.Errorf("%s: %q is not in api/hive-openapi.yaml", c.Name, e)
			}
		}
	}
}

// Names are never removed or renamed (ADR-0022). A ratchet: every name the
// list has had stays, including names whose feature ships in the next
// release (local_login and motion with v0.1.6, camera.retention with
// v0.1.9, storage and disk.health with v0.1.10). Add a name here when it joins the list.
func TestShippedNamesStay(t *testing.T) {
	shipped := []string{"archive.autolock", "archive.delete", "archive.encryption", "camera.identity", "camera.retention", "camera.sub_stream", "local_login", "motion", "updates",
		"storage",            // #150, v0.1.10
		"disk.health",        // #155, v0.1.10
		"camera.care",        // #163, v0.1.10
		"camera.sensitivity", // #157, v0.1.10
		"analytics.objects",  // #214, declared only while the object detector works
	}
	names := capability.Names(everything)
	for _, n := range shipped {
		if !slices.Contains(names, n) {
			t.Errorf("capability %q was removed or renamed; an incompatible change needs a new name", n)
		}
	}
}

func TestNamesAreUniqueAndSorted(t *testing.T) {
	names := capability.Names(everything)
	if !slices.IsSorted(names) || len(slices.Compact(slices.Clone(names))) != len(names) {
		t.Errorf("names must be unique and sorted: %v", names)
	}
}

// The app offers a camera's own retention only to hives that announce it
// (#124): retention_days is omitted for a camera on the hive-wide value, so
// the camera list cannot tell such a hive from one without the feature.
func TestPerCameraRetentionIsAnnounced(t *testing.T) {
	for _, c := range capability.All() {
		if c.Name == "camera.retention" {
			if !slices.Equal(c.Endpoints, []string{"PATCH /v0/cameras/{id}"}) {
				t.Fatalf("camera.retention endpoints = %v", c.Endpoints)
			}
			return
		}
	}
	t.Fatalf("camera.retention is not in %v", capability.Names(everything))
}
