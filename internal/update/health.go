package update

import "slices"

// Health is what a running Hive says about itself on its loopback API.
type Health struct {
	Version   Version
	Recording int // cameras recording
	// Cameras are the enabled ones; nil from a Hive that does not list them
	// (up to v0.1.13, one without a video engine, one with more than MaxCameras).
	Cameras []Camera
	// Rules are the names of the rules by which this version refuses a Camera;
	// nil from a Hive that does not say.
	Rules []string
	// WaitsForDisk: it has started, and waits for its data disk before it does
	// anything else. It says nothing about its Cameras.
	WaitsForDisk bool
}

// MaxCameras is how many Cameras a Hive lists; one with more gives the count
// alone. An updater reads 64 KiB of the answer (maxAnswer), and one with a list
// that is cut off is no answer. A Camera costs at most 100 bytes in the list, and
// 75 in the report of a rollback, which is in the same answer.
const MaxCameras = 300

// Camera is a Camera as the Hive names it to the updater, in /healthz
// (ADR-0018, amendment 2026-12-26). Both sides use this type, and they are of
// different versions in every update: only add to it.
type Camera struct {
	ID     string      `json:"id"`
	State  CameraState `json:"state"`
	Reason string      `json:"reason,omitempty"` // the offline reason; "" while recording, and before the first attempt has ended
	Rule   string      `json:"rule,omitempty"`   // the name of the rule, while refused
}

// CameraState is what the updater has to know of a Camera. One it does not
// know, from a newer Hive, is not recording.
type CameraState string

// The states.
const (
	CameraRecording CameraState = "recording"
	CameraRefused   CameraState = "refused" // by a rule of the Hive's own: waiting does not bring it back
	CameraOffline   CameraState = "offline"
)

// MissingCamera is a Camera that recorded before an update and in the new
// version's last answer neither recorded nor was excused.
type MissingCamera struct {
	Camera string `json:"camera"`
	Reason string `json:"reason,omitempty"` // the offline reason, when the new version gave one
	// SameRule: the new version refuses it by a rule that the old one enforced
	// too, and recorded it under. Either the rule is broken or the camera changed.
	SameRule bool `json:"same_rule,omitempty"`
}

// untried reports whether the Hive lists a Camera that it has neither connected
// nor failed to connect yet.
func (h Health) untried() bool {
	return slices.ContainsFunc(h.Cameras, func(c Camera) bool { return c.State == CameraOffline && c.Reason == "" })
}

// verdict is what a new version's answer says of the Cameras that recorded
// before the update.
type verdict struct {
	kept    bool
	missing []MissingCamera // why it is not kept; none when only the counts could be compared
	refused []Camera        // that recorded before and do not any more, by a new rule
	silent  bool            // it ran, and gave no answer at the end
}

// judge compares the answer of the version before the switch with one of the
// new version: every Camera that recorded must record, or be refused by a rule
// that the old version did not have. When one of the two does not list its Cameras the counts
// decide, and a refused Camera then counts as missing: whether it recorded
// before is not known.
func judge(before, after Health) verdict {
	if before.Cameras == nil || after.Cameras == nil {
		return verdict{kept: after.Recording >= before.Recording}
	}
	now := make(map[string]Camera, len(after.Cameras))
	for _, c := range after.Cameras {
		now[c.ID] = c
	}
	var out verdict
	for _, c := range before.Cameras {
		if c.State != CameraRecording {
			continue
		}
		is := now[c.ID]
		if is.State == CameraRecording {
			continue
		}
		byRule := is.State == CameraRefused && is.Rule != ""
		same := byRule && slices.Contains(before.Rules, is.Rule)
		if byRule && !same && before.Rules != nil {
			out.refused = append(out.refused, is)
			continue
		}
		out.missing = append(out.missing, MissingCamera{Camera: c.ID, Reason: is.Reason, SameRule: same})
	}
	out.kept = len(out.missing) == 0
	return out
}
