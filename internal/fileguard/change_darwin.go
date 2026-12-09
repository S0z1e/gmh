package fileguard

import (
	"fmt"
	"os"
	"syscall"
)

// ChangeTime returns the filesystem change timestamp for the open file.
func ChangeTime(_ *os.File, info os.FileInfo) (int64, error) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("file change time unavailable")
	}
	return st.Ctimespec.Sec*1e9 + st.Ctimespec.Nsec, nil
}
