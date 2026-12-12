//go:build windows

package fileguard

// NonblockRead is 0 on Windows where O_NONBLOCK is not applicable.
const NonblockRead = 0
