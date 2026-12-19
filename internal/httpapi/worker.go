package httpapi

// Worker routes shared by the control proxy and node handlers.
const (
	ContainersPath        = "/api/containers"
	StorageWorkspacePath  = "/api/storage/workspace"
	OwnersPath            = "/api/owners"
	MemberDiskPath        = "/api/member-disk"
	MemberContainerPrefix = "/api/containers/members/"
	InventoryPath         = "/api/worker/inventory"
)

type ContainerCandidate struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Owner     string `json:"owner"`
	MemberID  string `json:"member_id,omitempty"`
	ClaimedBy string `json:"claimed_by,omitempty"`
	Claimed   bool   `json:"claimed"`
}
