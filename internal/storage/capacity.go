package storage

import (
	"bufio"
	"io"
	"os"
	"strings"
	"syscall"
)

type Filesystem struct {
	Mount     string `json:"mount"`
	FS        string `json:"fs"`
	Total     uint64 `json:"total"`
	Used      uint64 `json:"used"`
	Available uint64 `json:"available"`
}

func capacity(fs syscall.Statfs_t) (uint64, uint64, uint64) {
	block := fs.Frsize
	if block <= 0 {
		block = fs.Bsize
	}
	b := uint64(block)
	return fs.Blocks * b, (fs.Blocks - fs.Bfree) * b, fs.Bavail * b
}

// Count a local block device once even when it has multiple bind mounts.
func Filesystems() []Filesystem {
	result := []Filesystem{}
	mounts, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return result
	}
	defer mounts.Close()
	for _, disk := range localMounts(mounts) {
		var stat syscall.Statfs_t
		if syscall.Statfs(disk.Mount, &stat) != nil || stat.Blocks == 0 {
			continue
		}
		disk.Total, disk.Used, disk.Available = capacity(stat)
		result = append(result, disk)
	}
	return result
}

func localMounts(mounts io.Reader) []Filesystem {
	result := []Filesystem{}
	lines := bufio.NewScanner(mounts)
	seen := map[string]bool{}
	for lines.Scan() {
		prefix, suffix, ok := strings.Cut(lines.Text(), " - ")
		fields, device := strings.Fields(prefix), strings.Fields(suffix)
		if !ok || len(fields) < 5 || len(device) < 2 || seen[fields[2]] {
			continue
		}
		path := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\134`, "\\").Replace(fields[4])
		if device[0] == "squashfs" || device[0] == "iso9660" || strings.HasPrefix(device[1], "/dev/loop") {
			continue
		}
		if path != "/" && (!strings.HasPrefix(device[1], "/dev/") || fields[3] != "/") {
			continue
		}
		seen[fields[2]] = true
		result = append(result, Filesystem{Mount: path, FS: device[0]})
	}
	return result
}
