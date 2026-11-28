//go:build windows

package tools

import (
	"io"
	"os"
	"strings"
)

const maxInlineBashArgBytes = 64 << 10

// prepareBashInvocation passes large scripts via `bash -s` on stdin so
// CreateProcess command-line length limits are not exceeded on Windows.
func prepareBashInvocation(command string) (bashArgs []string, extraFiles []*os.File, stdin io.Reader, cleanup func()) {
	if len(command) <= maxInlineBashArgBytes {
		return []string{"bash", "-c", command}, nil, nil, func() {}
	}
	return []string{"bash", "-s"}, nil, strings.NewReader(command), func() {}
}
