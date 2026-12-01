package session

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

func writerProcessIdentity(pid int) (string, error) {
	proc, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		// A missing PID is ESRCH from kill(2). sysctl returns EIO for the
		// same case, so both mean the recorded owner is gone.
		if errors.Is(err, unix.ESRCH) || errors.Is(err, unix.EIO) {
			return "", nil
		}
		return "", err
	}
	if int(proc.Proc.P_pid) != pid || proc.Proc.P_starttime.Sec <= 0 {
		return "", fmt.Errorf("process identity unavailable")
	}
	return fmt.Sprintf("%d:%d", proc.Proc.P_starttime.Sec, proc.Proc.P_starttime.Usec), nil
}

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
	if identity != owner.ProcessStarted {
		return false, true, nil
	}
	return processAlive(owner.PID), true, nil
}

func terminateWriterProcess(owner LockOwner) error {
	// Continue a stopped task before SIGTERM. Each signal re-reads the
	// kernel start time immediately beforehand so a recycled PID is not hit.
	if err := signalVerifiedDarwinWriter(owner, unix.SIGCONT); err != nil {
		return err
	}
	return signalVerifiedDarwinWriter(owner, unix.SIGTERM)
}

func escalateWriterProcess(owner LockOwner) error {
	return signalVerifiedDarwinWriter(owner, unix.SIGKILL)
}

func signalVerifiedDarwinWriter(owner LockOwner, sig unix.Signal) error {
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
	if err := unix.Kill(owner.PID, sig); err != nil {
		if errors.Is(err, unix.ESRCH) {
			return errWriterExited
		}
		return err
	}
	return nil
}
