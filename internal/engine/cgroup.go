package engine

import (
	"os"
	"strconv"
	"strings"
)

// CgroupMemoryMax holds the memory limit of the container (cgroup v2).
const CgroupMemoryMax = "/sys/fs/cgroup/memory.max"

// ContainerMemoryLimit reads a cgroup memory limit in bytes; false when
// there is none or it cannot be read.
func ContainerMemoryLimit(path string) (int64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil || n <= 0 { // "max": no limit
		return 0, false
	}
	return n, true
}
