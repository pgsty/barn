package process

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func processStarted(pid int) (string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", fmt.Errorf("read Linux process start identity: %w", err)
	}
	return parseProcStatStart(data)
}

func parseProcStatStart(data []byte) (string, error) {
	line := strings.TrimSpace(string(data))
	closing := strings.LastIndexByte(line, ')')
	if closing < 0 || closing+1 >= len(line) {
		return "", errors.New("process stat lacks a complete command field")
	}
	fields := strings.Fields(line[closing+1:])
	// fields[0] is stat field 3 (state); field 22 (starttime) is index 19.
	if len(fields) <= 19 {
		return "", errors.New("process stat lacks starttime field 22")
	}
	start, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil || start == 0 {
		return "", errors.New("process stat starttime is invalid")
	}
	return "procstat:" + strconv.FormatUint(start, 10), nil
}

func processArgv(pid int) ([]string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return nil, fmt.Errorf("read Linux process argv: %w", err)
	}
	return parseNULArgv(data)
}

func parseNULArgv(data []byte) ([]string, error) {
	if len(data) == 0 {
		return nil, errors.New("process argv bytes are empty")
	}
	if data[len(data)-1] == 0 {
		data = data[:len(data)-1]
	}
	parts := bytes.Split(data, []byte{0})
	argv := make([]string, len(parts))
	for index, part := range parts {
		argv[index] = string(part)
	}
	if len(argv) == 0 || argv[0] == "" {
		return nil, errors.New("process argv has no executable")
	}
	return argv, nil
}

func userProcessPIDs(uid int) ([]int, error) {
	if uid < 0 {
		return nil, errors.New("process UID must not be negative")
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, fmt.Errorf("list Linux user processes: %w", err)
	}
	pids := make([]int, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, convErr := strconv.Atoi(entry.Name())
		if convErr != nil || pid <= 0 {
			continue
		}
		info, statErr := os.Lstat(filepath.Join("/proc", entry.Name()))
		if statErr != nil {
			continue
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(stat.Uid) != uid {
			continue
		}
		pids = append(pids, pid)
	}
	return pids, nil
}
