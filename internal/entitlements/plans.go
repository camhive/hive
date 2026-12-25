package entitlements

// Plan ids (ADR-0028). Values are data: the admin edits them in the database
// (#36); these are the seed.
const (
	PlanFree      = "free"
	PlanSupporter = "supporter"
)

// Plans returns the seed plans. What the hive computes is free at its highest
// value on both; they differ only where the cloud does the work (ADR-0028).
func Plans() []Plan {
	return []Plan{
		{ID: PlanFree, Name: "Free", Entitlements: Set{
			HivesMax: I(3), MembersMax: I(4), SharesMax: I(5), SessionsConcurrent: I(4), RemoteQuality: S("full"),
			ExportRemotePerDay: I(Unlimited), ExportMaxMinutes: I(60), ExportAPI: B(false), NotifyChannels: S("all"), NotifyDevices: I(5),
			AnalyticsLevel: S("full"), PTZEnabled: B(true), RetentionDaysMax: I(Unlimited), UpdatesEarlyAccess: B(false), RemoteAccessEnabled: B(true),
		}},
		{ID: PlanSupporter, Name: "Supporter", Entitlements: Set{
			HivesMax: I(10), MembersMax: I(14), SharesMax: I(15), SessionsConcurrent: I(10), RemoteQuality: S("full"),
			ExportRemotePerDay: I(Unlimited), ExportMaxMinutes: I(Unlimited), ExportAPI: B(true), NotifyChannels: S("all"), NotifyDevices: I(20),
			AnalyticsLevel: S("full"), PTZEnabled: B(true), RetentionDaysMax: I(Unlimited), UpdatesEarlyAccess: B(true), RemoteAccessEnabled: B(true),
		}},
	}
}

// PlanByID returns a seed plan.
func PlanByID(id string) (Plan, bool) {
	for _, p := range Plans() {
		if p.ID == id {
			return p, true
		}
	}
	return Plan{}, false
}
