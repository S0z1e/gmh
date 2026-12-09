package rpc

import (
	"io"
	"os"
	"sync"
	"time"

	"minimalharness/internal/fileguard"
)

type replayFileVersion struct {
	info   os.FileInfo
	change int64
}

// Filesystems can round timestamps to whole seconds or two-second ticks.
// A scan starting in that interval can race a same-size rewrite whose writer
// restores mtime, leaving even the inode's change timestamp indistinguishable.
const replayTimestampWindow = 2 * time.Second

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
	mu        sync.Mutex
	version   replayFileVersion
	firstSeen time.Time
	conns     []replayConnectionSummary
	health    string // empty until a settled scan has been cached

	readAll func(io.Reader) ([]byte, error) // tests count payload reads
	now     func() time.Time                // tests advance the observation window
}

func (c *replayConnectionCache) list(sessionID string) ([]replayConnectionSummary, string, bool, error) {
	f, info, err := openReplaySnapshot(sessionID)
	if err != nil || f == nil {
		return nil, replayHealthOK, false, err
	}
	version := replayVersion(f, info)
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now
	if c.now != nil {
		now = c.now
	}
	observed := now()
	if !c.version.matches(version) {
		c.version, c.firstSeen = version, observed
		c.conns, c.health = nil, ""
	}
	if c.health != "" {
		f.Close()
		return c.conns, c.health, true, nil
	}
	// Use this process's monotonic interval; the filesystem may have a
	// different wall clock. Admit only a scan that starts after the window.
	settled := version.info != nil && observed.Sub(c.firstSeen) >= replayTimestampWindow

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
	if settled && err == nil && int64(len(snapshot)) == info.Size() && version.matches(end) {
		c.conns, c.health = conns, health
	}
	return conns, health, true, err
}
