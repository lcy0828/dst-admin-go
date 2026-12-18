package shards

import (
	"crypto/sha256"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"

	"github.com/shirou/gopsutil/v3/host"
)

// HostBoot identifies a kernel boot, not an Agent, container or panel process.
// Only a digest travels over the wire. Missing evidence disables boot recovery.
var HostBoot = sync.OnceValue(func() string {
	var id string
	if runtime.GOOS == "linux" {
		data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
		if err != nil {
			return ""
		}
		id = strings.TrimSpace(string(data))
	} else if boot, err := host.BootTime(); err == nil && boot > 0 {
		id = fmt.Sprint(boot)
	}
	if id == "" {
		return ""
	}
	digest := sha256.Sum256([]byte("dst-admin/boot/v1/" + id))
	return fmt.Sprintf("%x", digest[:16])
})
