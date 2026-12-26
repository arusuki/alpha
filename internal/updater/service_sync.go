package updater

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// The receipt is independent of the main binary version: an older installer
// may have installed the new worker without updating its service containers.
type serviceSync struct {
	Tag   string `json:"tag"`
	State string `json:"state"`
}

func serviceReceipt(directory string) (serviceSync, error) {
	raw, err := os.ReadFile(filepath.Join(directory, "update-services.json"))
	if os.IsNotExist(err) {
		return serviceSync{}, nil
	}
	if err != nil {
		return serviceSync{}, err
	}
	var s serviceSync
	if json.Unmarshal(raw, &s) != nil || ValidateTag(s.Tag) != nil || (s.State != "attempted" && s.State != "completed") {
		return serviceSync{}, fmt.Errorf("invalid service update receipt: inspect update-services.json; use a new data directory for incompatible formats")
	}
	return s, nil
}

func ServicesAttempted(directory, tag string) (bool, error) {
	s, err := serviceReceipt(directory)
	return s.Tag != "" && s.Tag == tag, err
}

func MarkServicesAttempted(directory, tag string) error {
	return writeServiceSync(directory, tag, "attempted")
}

func writeServiceSync(directory, tag, state string) error {
	if err := ValidateTag(tag); err != nil {
		return err
	}
	return WriteJSON(filepath.Join(directory, "update-services.json"), serviceSync{Tag: tag, State: state})
}
