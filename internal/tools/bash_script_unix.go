//go:build !windows

package tools

import (
	"io"
	"os"
	"runtime"
	"strings"
)

const maxInlineBashArgBytes = 64 << 10

// prepareBashInvocation avoids exceeding Linux's 128 KiB per-argument limit
// (MAX_ARG_STRLEN) by passing scripts larger than maxInlineBashArgBytes via an
// unlinked temporary script file descriptor (/proc/self/fd/3 on Linux, /dev/fd/3
// on other Unix systems), leaving stdin free as /dev/null.
func prepareBashInvocation(command string) (bashArgs []string, extraFiles []*os.File, stdin io.Reader, cleanup func()) {
	if len(command) <= maxInlineBashArgBytes {
		return []string{"bash", "-c", command}, nil, nil, func() {}
	}
	f, err := os.CreateTemp("", "gmh-bash-*")
	if err != nil {
		return []string{"bash", "-s"}, nil, strings.NewReader(command), func() {}
	}
	_ = os.Remove(f.Name())
	if _, err := io.WriteString(f, command); err != nil {
		_ = f.Close()
		return []string{"bash", "-s"}, nil, strings.NewReader(command), func() {}
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return []string{"bash", "-s"}, nil, strings.NewReader(command), func() {}
	}
	fdPath := "/dev/fd/3"
	if runtime.GOOS == "linux" {
		fdPath = "/proc/self/fd/3"
	}
	return []string{"bash", fdPath}, []*os.File{f}, nil, func() { _ = f.Close() }
}
