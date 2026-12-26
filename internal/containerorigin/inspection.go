package containerorigin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

type Mount struct {
	Type, Source, Destination string
	RW                        bool
}
type (
	Binding struct{ HostIP, HostPort string }
	Device  struct {
		Driver       string
		Count        int
		DeviceIDs    []string
		Capabilities [][]string
	}
)

// Inspection retains the complete immutable Docker fields for fingerprinting.
// Both the worker and the privileged network helper verify this same record.
type Inspection struct {
	ID     string `json:"Id"`
	Name   string
	Image  string
	Config struct {
		Image, Hostname, User string
		Tty                   bool
		Cmd, Entrypoint, Env  []string
		Labels                map[string]string
	}
	HostConfig struct {
		NetworkMode, IpcMode, PidMode          string
		Privileged, ReadonlyRootfs, AutoRemove bool
		RestartPolicy                          struct{ Name string }
		Ulimits                                []struct {
			Name       string
			Soft, Hard int64
		}
		DeviceRequests []Device
		PortBindings   map[string][]Binding
	}
	State struct {
		Status                            string
		Running, Paused, Restarting, Dead bool
	}
	Mounts []Mount
	raw    map[string]json.RawMessage
}

func ParseInspection(out, ref string) (Inspection, error) {
	var c Inspection
	var err error
	var rows []json.RawMessage
	if json.Unmarshal([]byte(out), &rows) != nil || len(rows) != 1 {
		return c, fmt.Errorf("Docker inspect 未返回唯一容器")
	}
	if err = json.Unmarshal(rows[0], &c); err != nil {
		return c, fmt.Errorf("Docker inspect 格式无效: %w", err)
	}
	if !ValidID(c.ID) {
		return c, fmt.Errorf("Docker 未返回完整容器 ID")
	}
	if (ValidID(ref) && ref != c.ID) || (!ValidID(ref) && strings.TrimPrefix(c.Name, "/") != ref) {
		return c, fmt.Errorf("Docker 返回的容器与请求不一致")
	}
	if err = json.Unmarshal(rows[0], &c.raw); err != nil {
		return c, err
	}
	return c, nil
}

func fingerprintConfig(c Inspection) (map[string]any, []string) {
	// Hash immutable config (including old embedded passwords) without storing or
	// returning it. Runtime state, network addresses and log paths are excluded.
	values := map[string]any{"Id": c.ID, "Name": c.Name, "Image": c.Image, "Config": c.raw["Config"], "HostConfig": c.raw["HostConfig"], "Mounts": c.raw["Mounts"]}
	raw, _ := json.Marshal(values)
	var canonical map[string]any
	_ = json.Unmarshal(raw, &canonical)
	// Mount ordering in inspect has no semantic meaning and may change across
	// daemon restarts. Preserve every mount field while normalizing its order.
	if mounts, ok := canonical["Mounts"].([]any); ok {
		slices.SortFunc(mounts, func(a, b any) int {
			left, _ := a.(map[string]any)
			right, _ := b.(map[string]any)
			ld, _ := left["Destination"].(string)
			rd, _ := right["Destination"].(string)
			return strings.Compare(ld, rd)
		})
	}
	// Docker may return null or [] for each unset DNS list. An absent field,
	// a nonempty list (including its order), and all other fields stay distinct.
	host, _ := canonical["HostConfig"].(map[string]any)
	var emptyDNS []string
	for _, key := range []string{"Dns", "DnsOptions", "DnsSearch"} {
		value, present := host[key]
		list, isList := value.([]any)
		if present && (value == nil || isList && len(list) == 0) {
			host[key] = []any{}
			emptyDNS = append(emptyDNS, key)
		}
	}
	return canonical, emptyDNS
}

func configDigest(config map[string]any) string {
	raw, _ := json.Marshal(config)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (c Inspection) Fingerprint() string {
	config, _ := fingerprintConfig(c)
	return configDigest(config)
}

func (c Inspection) MatchesFingerprint(expected string) bool {
	config, emptyDNS := fingerprintConfig(c)
	if configDigest(config) == expected {
		return true
	}
	// Existing records contain only the digest. Reconstruct the possible
	// null/[] spellings of the empty lists without trusting a new baseline.
	host, _ := config["HostConfig"].(map[string]any)
	for mask := 1; mask < 1<<len(emptyDNS); mask++ {
		for i, key := range emptyDNS {
			if mask&(1<<i) != 0 {
				host[key] = nil
			} else {
				host[key] = []any{}
			}
		}
		if configDigest(config) == expected {
			return true
		}
	}
	return false
}
