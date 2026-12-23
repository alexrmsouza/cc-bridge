//go:build linux

package sessions

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func localPIDDomain() string {
	machine, _ := os.ReadFile("/etc/machine-id")
	namespace, _ := os.Readlink("/proc/self/ns/pid")
	return "linux:" + strings.TrimSpace(string(machine)) + ":" + namespace
}

func liveProcess(ctx context.Context, pid int, start string) bool {
	if ctx.Err() != nil {
		return false
	}
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return false
	}
	raw := string(data)
	end := strings.LastIndexByte(raw, ')')
	if end < 0 {
		return false
	}
	fields := strings.Fields(raw[end+1:])
	return len(fields) > 19 && fields[0] != "Z" && fields[19] == start
}
