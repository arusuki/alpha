package httpapi

// Worker routes shared by the control proxy and node handlers.
const (
	ContainersPath        = "/api/containers"
	ScanSettingsPath      = "/api/settings"
	OwnersPath            = "/api/owners"
	MemberDiskPath        = "/api/member-disk"
	MemberContainerPrefix = "/api/containers/members/"
	InventoryPath         = "/api/worker/inventory"
)
