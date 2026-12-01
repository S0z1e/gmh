//go:build linux

package session

import (
	"fmt"
	"os"
	"strings"
)

func processStopped(pid int) (bool, error) {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	end := strings.LastIndexByte(string(stat), ')')
	if end < 0 {
		return false, fmt.Errorf("unreadable process stat")
	}
	fields := strings.Fields(string(stat[end+1:]))
	if len(fields) == 0 {
		return false, fmt.Errorf("unreadable process stat")
	}
	state := fields[0]
	return state == "T" || state == "t", nil
}
