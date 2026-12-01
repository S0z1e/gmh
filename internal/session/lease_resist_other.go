//go:build !unix

package session

func resistWriterTermination(LockOwner, func(LockOwner) error) {}
