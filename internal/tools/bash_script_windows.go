//go:build windows

package tools

import (
	"io"
	"os"
	"strings"
	"syscall"
	"unicode/utf16"
)

// CreateProcessW limits lpCommandLine to 32,767 UTF-16 code units; reserve
// headroom for resolved executable path and quoting overhead.
const maxWindowsInlineCmdUTF16 = 30000

func windowsCommandLineUTF16Len(args []string) int {
	total := 0
	for i, a := range args {
		if i > 0 {
			total++
		}
		total += len(utf16.Encode([]rune(syscall.EscapeArg(a))))
	}
	return total
}

// prepareBashInvocation passes large scripts via `bash -s` on stdin whenever the
// escaped Windows command line would approach CreateProcessW's 32,767 UTF-16
// code-unit limit.
func prepareBashInvocation(command string) (bashArgs []string, extraFiles []*os.File, stdin io.Reader, cleanup func()) {
	inline := []string{"bash", "-c", command}
	if windowsCommandLineUTF16Len(inline) <= maxWindowsInlineCmdUTF16 {
		return inline, nil, nil, func() {}
	}
	return []string{"bash", "-s"}, nil, strings.NewReader(command), func() {}
}
