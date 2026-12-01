package session

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

func writerOwnership(owner LockOwner) (alive, proven bool, err error) {
	if owner.PID <= 0 || owner.ProcessStarted == "" {
		return false, false, nil
	}
	identity, err := writerProcessIdentity(owner.PID)
	if err != nil {
		return false, false, err
	}
	if identity == "" {
		return false, true, nil
	}
	if identity == owner.ProcessStarted {
		return processAlive(owner.PID), true, nil
	}
	// Records written before the boot ID was added contain only the start
	// ticks. Their format is unproven whether or not those ticks still match:
	// a recycled PID can share the raw start time, and a mismatch must not
	// be read as proof that this PID is a dead owner.
	if linuxLegacyStartTicks(owner.ProcessStarted) {
		return false, false, nil
	}
	return false, true, nil
}

func linuxLegacyStartTicks(recorded string) bool {
	if recorded == "" || strings.Contains(recorded, ":") {
		return false
	}
	for _, c := range recorded {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func writerProcessIdentity(pid int) (string, error) {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		if os.IsNotExist(err) || errors.Is(err, unix.ESRCH) {
			return "", nil
		}
		return "", err
	}
	start, err := linuxStartTicks(stat)
	if err != nil {
		return "", err
	}
	boot, err := linuxWriterBootID()
	if err != nil {
		return "", err
	}
	if boot == "" {
		return "", fmt.Errorf("linux boot id unavailable")
	}
	return boot + ":" + start, nil
}

func linuxStartTicks(stat []byte) (string, error) {
	// The process name can contain spaces and parentheses. The start time
	// is field 22, or index 19 when counting from the state (field 3).
	end := strings.LastIndexByte(string(stat), ')')
	if end < 0 {
		return "", fmt.Errorf("unreadable process stat")
	}
	fields := strings.Fields(string(stat[end+1:]))
	if len(fields) <= 19 {
		return "", fmt.Errorf("unreadable process stat")
	}
	return fields[19], nil
}

func linuxWriterBootID() (string, error) {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func terminateWriterProcess(owner LockOwner) error {
	fd, err := unix.PidfdOpen(owner.PID, 0)
	if err != nil {
		if errors.Is(err, unix.ESRCH) {
			return errWriterExited
		}
		return err
	}
	defer unix.Close(fd)
	if err := signalVerifiedLinuxWriter(fd, owner, unix.SIGCONT); err != nil {
		return err
	}
	// SIGCONT can fail with ESRCH when the task exits between the two calls.
	// Re-verify so a reused pidfd is not signalled, and treat a gone owner as exited.
	return signalVerifiedLinuxWriter(fd, owner, unix.SIGTERM)
}

func escalateWriterProcess(owner LockOwner) error {
	fd, err := unix.PidfdOpen(owner.PID, 0)
	if err != nil {
		if errors.Is(err, unix.ESRCH) {
			return errWriterExited
		}
		return err
	}
	defer unix.Close(fd)
	return signalVerifiedLinuxWriter(fd, owner, unix.SIGKILL)
}

func signalVerifiedLinuxWriter(fd int, owner LockOwner, sig unix.Signal) error {
	identity, err := writerProcessIdentity(owner.PID)
	if err != nil {
		return err
	}
	if identity == "" {
		return errWriterExited
	}
	if identity != owner.ProcessStarted {
		return fmt.Errorf("process identity changed")
	}
	if err := unix.PidfdSendSignal(fd, sig, nil, 0); err != nil {
		if errors.Is(err, unix.ESRCH) {
			return errWriterExited
		}
		return err
	}
	return nil
}
