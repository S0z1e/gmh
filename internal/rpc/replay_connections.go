package rpc

import (
	"io"
	"os"
	"sync"

	"minimalharness/internal/fileguard"
)

type replayFileVersion struct {
	info   os.FileInfo
	change int64
}

func replayVersion(f *os.File, info os.FileInfo) replayFileVersion {
	if info == nil || info.Size() > maxReplayLogBytes {
		return replayFileVersion{}
	}
	change, err := fileguard.ChangeTime(f, info)
	if err != nil || change == 0 {
		return replayFileVersion{}
	}
	return replayFileVersion{info, change}
}

func (v replayFileVersion) matches(other replayFileVersion) bool {
	return v.info != nil && other.info != nil && v.change == other.change &&
		v.info.Size() == other.info.Size() && v.info.ModTime().Equal(other.info.ModTime()) &&
		os.SameFile(v.info, other.info)
}

// Keep only the last capped-size log's immutable summaries. The listing
// mutex coalesces concurrent scans without taking the server's writer lock.
type replayConnectionCache struct {
	mu     sync.Mutex
	last   replayFileVersion
	conns  []replayConnectionSummary
	health string

	readAll func(io.Reader) ([]byte, error) // tests count payload reads
}

func (c *replayConnectionCache) list(sessionID string) ([]replayConnectionSummary, string, bool, error) {
	f, info, err := openReplaySnapshot(sessionID)
	if err != nil || f == nil {
		return nil, replayHealthOK, false, err
	}
	version := replayVersion(f, info)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.last.matches(version) {
		f.Close()
		return c.conns, c.health, true, nil
	}

	read := c.readAll
	if read == nil {
		read = io.ReadAll
	}
	snapshot, err := read(io.LimitReader(f, info.Size()))
	// A writer can change the log after we capture its extent. Only reuse
	// bytes read from one stable generation of this same open file.
	after, _ := f.Stat()
	end := replayVersion(f, after)
	f.Close()
	if err != nil {
		return nil, replayHealthOK, false, err
	}
	conns, health, err := summarizeReplayConnections(snapshot)
	if err == nil && int64(len(snapshot)) == info.Size() && version.matches(end) {
		c.last, c.conns, c.health = version, conns, health
	}
	return conns, health, true, err
}
