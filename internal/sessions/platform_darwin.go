//go:build darwin

package sessions

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// The published reverse-engineered registry specification describes this
// literal for Darwin. Live macOS compatibility is not yet verified.
func localPIDDomain() string { return "linux" }

func liveProcess(ctx context.Context, pid int, start string) bool {
	cmd := exec.CommandContext(ctx, "/bin/ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
	data, err := cmd.Output()
	return err == nil && strings.TrimSpace(string(data)) == start
}
