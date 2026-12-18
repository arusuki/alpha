package httpapi

import "regexp"

var ScanJobRoute = regexp.MustCompile(`^/api/jobs/([a-f0-9]{32})(/cancel|/view|/expand)?$`)

// Worker routes shared by the control proxy and node handlers.
const (
	ContainersPath        = "/api/containers"
	StorageWorkspacePath  = "/api/storage/workspace"
	ScanSettingsPath      = "/api/settings"
	OwnersPath            = "/api/owners"
	MemberDiskPath        = "/api/member-disk"
	MemberContainerPrefix = "/api/containers/members/"
	InventoryPath         = "/api/worker/inventory"
)
