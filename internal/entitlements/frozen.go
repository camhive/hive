package entitlements

import "slices"

// frozen is what the license's `token` may carry: the keys, and for Enum
// keys the values, every hive version can read. Hives up to v0.1.12 refuse
// a whole license over one key or value they do not know, and any hive can
// come to run an older version again (ADR-0025, decision 6, "Rollout").
//
// It is the registry as of v0.1.11 (the same from v0.1.0 to v0.1.12) and
// NEVER CHANGES: a new key or value goes into the registry only and
// reaches hives in `token_ext`. tools/downgrade-check.sh checks it against
// v0.1.11's own decoder.
//
// Nor may a key listed here be removed from the registry or change its type
// while hives at v0.1.12 or older may run: a removed key would leave `token`
// too, and those hives would silently apply their own default, which is the
// permissive one for ptz.enabled, remote.enabled and
// archive.retention_days_max. The downgrade check does not notice that, nor
// a flag or count that became an enum;
// TestEveryFrozenKeyAndValueIsStillInTheRegistry does.
var frozen = map[Key][]string{
	HivesMax:            nil,
	MembersMax:          nil,
	SharesMax:           nil,
	SessionsConcurrent:  nil,
	RemoteQuality:       {"sub", "full"},
	ExportRemotePerDay:  nil,
	ExportMaxMinutes:    nil,
	ExportAPI:           nil,
	NotifyChannels:      {"basic", "rich", "all"},
	NotifyDevices:       nil,
	AnalyticsLevel:      {"motion", "objects", "full"},
	PTZEnabled:          nil,
	RetentionDaysMax:    nil,
	UpdatesEarlyAccess:  nil,
	RemoteAccessEnabled: nil,
}

// Frozen maps the set down to what every hive version can read: a newer
// enum value becomes the highest frozen value below it (persons → motion),
// and what has no such value is left out, so the hive applies its default.
func (s Set) Frozen() Set {
	out := Set{}
	for k, v := range s {
		known, ok := frozen[k]
		if !ok {
			continue
		}
		if d := defs[k]; d.Type == Enum {
			if v.Str, ok = mapDown(d, v.Str, known); !ok {
				// Below every frozen value. The hive's default is then the
				// lowest it has, but only because v0.1.11's defaults of its
				// three enums are each the first value.
				continue
			}
		}
		out[k] = v
	}
	return out
}

// mapDown finds the highest of the known values at or below value.
func mapDown(d Def, value string, known []string) (string, bool) {
	for i := enumIndex(d, value); i >= 0; i-- {
		if slices.Contains(known, d.Enum[i]) {
			return d.Enum[i], true
		}
	}
	return "", false
}
