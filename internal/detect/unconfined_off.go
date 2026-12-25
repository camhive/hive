//go:build !camhive_detect_unconfined

package detect

// unconfinedBuild: only a build with the tag camhive_detect_unconfined runs a
// sidecar that says it is not confined (its AddressSanitizer build does).
// No configuration, flag or environment can switch it on in a release.
const unconfinedBuild = false
