package linuxhost

import (
	"bufio"
	"os"
	"runtime"
	"strconv"
	"strings"
)

// hostSize reads this machine's memory (MemTotal) and logical CPUs.
// Memory is 0 when /proc/meminfo cannot be read.
func hostSize() (mem int64, cpus int) {
	return memTotal("/proc/meminfo"), runtime.NumCPU()
}

// memTotal parses the MemTotal line of a /proc/meminfo file, in bytes.
func memTotal(path string) int64 {
	f, err := os.Open(path) //nolint:gosec // /proc/meminfo, or a test file
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		rest, ok := strings.CutPrefix(sc.Text(), "MemTotal:")
		if !ok {
			continue
		}
		kb, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(rest), " kB"), 10, 64)
		if err != nil {
			return 0
		}
		return kb * 1024
	}
	return 0
}
