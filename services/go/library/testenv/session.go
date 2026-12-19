package testenv

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// SessionID returns a session-scoped identity for testcontainers resources.
// All test binaries launched by one `go test`/gotestsum invocation share the
// parent process, so they derive the same id and can share containers via
// reuse-by-name; a different invocation derives a different id, so it always
// gets a fresh container and can never attach to another session's leftover.
//
// It mirrors testcontainers' internal session derivation (internal/core
// bootstrap.go): sha256(parentPID, parentStartTime). The start time is
// required because PIDs get recycled — a later invocation can inherit the
// same parent PID, and only the (pid, start time) tuple uniquely identifies
// a process instance. A random id is the fallback when /proc is unavailable
// (still unique per session, just without same-invocation sharing).
func SessionID() string {
	parentPid := os.Getppid()
	startTime, err := parentStartTime(parentPid)
	if err != nil {
		var b [16]byte
		_, _ = rand.Read(b[:])
		return hex.EncodeToString(b[:])
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "testcontainers-go:%d:%d", parentPid, startTime))
	return hex.EncodeToString(sum[:])
}

// SessionScopedName appends the session id to the sanitized container name:
// services named with it are shared by all packages of one test session and
// always fresh across sessions.
func SessionScopedName(serviceName, imageName string) string {
	return SanitizeContainerName(serviceName, imageName) + "_" + SessionID()
}

// parentStartTime returns the parent process start time in clock ticks since
// boot, read from /proc/<pid>/stat (field 22), matching the input
// testcontainers hashes for its session id.
func parentStartTime(pid int) (int64, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	commEnd := strings.LastIndex(string(data), ")")
	if commEnd < 0 || commEnd+2 >= len(data) {
		return 0, fmt.Errorf("malformed /proc/%d/stat", pid)
	}
	fields := strings.Fields(string(data[commEnd+2:]))
	// After stripping "pid (comm)", fields[0] is state (field 3); starttime is
	// field 22, i.e. index 19.
	if len(fields) < 20 {
		return 0, fmt.Errorf("short /proc/%d/stat", pid)
	}
	return strconv.ParseInt(fields[19], 10, 64)
}
