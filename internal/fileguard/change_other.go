//go:build !darwin && !linux && !windows

package fileguard

import (
	"fmt"
	"os"
)

func ChangeTime(*os.File, os.FileInfo) (int64, error) {
	return 0, fmt.Errorf("file change time is unsupported on this platform")
}
