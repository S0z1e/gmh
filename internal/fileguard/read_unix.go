//go:build !windows

package fileguard

import "syscall"

// NonblockRead prevents opening a FIFO/special file from blocking before Stat.
const NonblockRead = syscall.O_NONBLOCK
