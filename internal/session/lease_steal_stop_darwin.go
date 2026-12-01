//go:build darwin

package session

import "golang.org/x/sys/unix"

func processStopped(pid int) (bool, error) {
	proc, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return false, err
	}
	// proc.h: SRUN=2, SSLEEP=3, SSTOP=4, SZOMB=5.
	return proc.Proc.P_stat == 4, nil
}
