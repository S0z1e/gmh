//go:build windows

package tools

import "os"

func syncRootDirectory(*os.Root) error { return nil }
