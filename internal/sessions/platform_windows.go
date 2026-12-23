package sessions

import (
	"context"
	"os"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/sys/windows"
)

var pipePattern = regexp.MustCompile(`(?i)^\\\\\.\\pipe\\(?:LOCAL\\)?cc-msg-[0-9a-f]{32}$`)

func localPIDDomain() string {
	host, _ := os.Hostname()
	return "win32:" + strings.ToLower(host)
}

func validSocket(path string, _ int) bool {
	return pipePattern.MatchString(path)
}

func liveProcess(ctx context.Context, pid int, start string) bool {
	if ctx.Err() != nil {
		return false
	}
	// PROCESS_QUERY_LIMITED_INFORMATION is enough to read process creation time.
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(process)
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(process, &created, &exited, &kernel, &user); err != nil {
		return false
	}
	if exited.HighDateTime != 0 || exited.LowDateTime != 0 {
		return false
	}
	actual := uint64(created.HighDateTime)<<32 | uint64(created.LowDateTime)
	expected, err := strconv.ParseUint(start, 10, 64)
	return err == nil && expected == actual
}
