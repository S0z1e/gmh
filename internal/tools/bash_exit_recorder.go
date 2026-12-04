package tools

import (
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"
)

type bashExitRecorder struct {
	ready      *os.File
	launch     *os.File
	childFiles []*os.File
	env        []string
}

func (r *bashExitRecorder) closeChildFiles() {
	if r != nil {
		for _, f := range r.childFiles {
			_ = f.Close()
		}
		r.childFiles = nil
	}
}

func (r *bashExitRecorder) close() {
	if r != nil {
		r.closeChildFiles()
		_ = r.ready.Close()
		_ = r.launch.Close()
	}
}

func (r *bashExitRecorder) readKey() ([]byte, error) {
	if r == nil {
		return nil, nil
	}
	defer r.ready.Close()
	_ = r.ready.SetReadDeadline(time.Now().Add(5 * time.Second))
	key := make([]byte, ed25519.PublicKeySize)
	if _, err := io.ReadFull(r.ready, key); err != nil {
		return nil, fmt.Errorf("start Linux job exit recorder: %w", err)
	}
	return key, nil
}

func (r *bashExitRecorder) release() error {
	_ = r.launch.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := json.NewEncoder(r.launch).Encode(r.env); err != nil {
		return fmt.Errorf("release Linux job launch: %w", err)
	}
	return nil
}
