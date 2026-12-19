package storage

import (
	"strings"
	"syscall"
	"testing"
)

func TestLiveCapacitySkipsImagesAndBindDuplicates(t *testing.T) {
	const mounts = `29 1 259:2 / / rw - ext4 /dev/nvme0n1p2 rw
30 1 7:1 / /snap/core ro - squashfs /dev/loop1 ro
31 1 259:2 /home /bind rw - ext4 /dev/nvme0n1p2 rw
32 1 0:9 / /tmp rw - tmpfs tmpfs rw
33 1 8:1 / /training\040data rw - xfs /dev/sda1 rw
`
	got := localMounts(strings.NewReader(mounts))
	total, used, available := capacity(syscall.Statfs_t{Blocks: 100, Bfree: 20, Bavail: 17, Bsize: 4096})
	if total != 100*4096 || len(got) != 2 || got[0].Mount != "/" || got[1].Mount != "/training data" || used != 80*4096 || available != 17*4096 {
		t.Fatal(got)
	}
}
