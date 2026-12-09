package session

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"minimalharness/internal/checkpoint"
	"minimalharness/internal/llm"
	"os"
	"path/filepath"
	"time"
)

const artifactRetention = 7 * 24 * time.Hour
const maxRetentionScanBytes = 512 << 20

// Child histories can be the only remaining references to an image. Include
// their transcripts and recovery fragments in the same bounded scan as sessions.
func retentionPaths() ([]string, error) {
	entries, err := artifactEntries()
	if err != nil {
		return nil, err
	}
	var paths []string
	remaining := maxArtifactScan - len(entries)
	for _, entry := range entries {
		path := filepath.Join(Dir(), entry.Name())
		paths = append(paths, path)
		if !entry.IsDir() || ValidateSessionID(entry.Name()) != nil {
			continue
		}
		dir := filepath.Join(path, subtaskDir)
		st, err := os.Lstat(dir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !st.IsDir() {
			return nil, fmt.Errorf("subtask transcript directory must not be an alias: %s", dir)
		}
		f, err := os.OpenFile(dir, os.O_RDONLY|metadataReadFlags, 0)
		if err != nil {
			return nil, err
		}
		children, err := readArtifactEntries(f, remaining)
		f.Close()
		if err != nil {
			return nil, err
		}
		remaining -= len(children)
		for _, child := range children {
			paths = append(paths, filepath.Join(dir, child.Name()))
		}
	}
	return paths, nil
}

type PruneReport struct {
	DeletedBlobs      int   `json:"deleted_blobs"`
	ReclaimedBytes    int64 `json:"reclaimed_bytes"`
	DeletedReplayLogs int   `json:"deleted_replay_logs,omitempty"`
}

// Checkpoints store structured facts in a JSON string. Compaction can
// embed several checkpoint messages in one physical transcript record.
func collectCheckpointImageRefs(line []byte, msg llm.Message, add func(string) error) error {
	messages := []llm.Message{msg}
	if msg.Role == compactMarkerRole {
		var compact struct {
			Messages []llm.Message `json:"messages"`
		}
		if err := json.Unmarshal(line, &compact); err != nil {
			return err
		}
		messages = compact.Messages
	}
	for _, message := range messages {
		if message.Kind != "checkpoint" {
			continue
		}
		state, err := checkpoint.Decode([]byte(message.Content))
		if err != nil {
			return fmt.Errorf("cannot scan checkpoint image references: %w", err)
		}
		for _, artifact := range state.Artifacts {
			if artifact.Kind == "image" && artifact.SHA256 != "" {
				if err := add(artifact.SHA256); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// PruneArtifacts explicitly reclaims old image blobs only after a complete
// reference scan. Archives, cleared history and recovery records all retain
// their references. Unknown/corrupt/incomplete history disables reclamation.
// Session deletion handles the owned output family; delivered output receipts
// separately govern the seven-day capture retention policy.
func PruneArtifacts(ctx context.Context, now time.Time) (PruneReport, error) {
	var report PruneReport
	unlock, err := lockManagement()
	if err != nil {
		return report, err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return report, err
	}
	if _, err := recoverOperations(); err != nil {
		return report, err
	}
	if dir, err := metadataDirectory(".operations", false); err == nil {
		f, err := os.Open(dir)
		if err != nil {
			return report, err
		}
		entries, err := f.ReadDir(maxSessionArtifacts + 1)
		f.Close()
		if err != nil && err != io.EOF {
			return report, err
		}
		if len(entries) > maxSessionArtifacts {
			return report, fmt.Errorf("too many pending artifact operations")
		}
		for _, entry := range entries {
			if filepath.Ext(entry.Name()) == ".json" {
				return report, fmt.Errorf("artifact operation pending; retry pruning after its writer closes")
			}
		}
	} else if !os.IsNotExist(err) {
		return report, err
	}
	paths, err := retentionPaths()
	if err != nil {
		return report, err
	}
	refs := map[string]bool{}
	add := func(digest string) error {
		refs[digest] = true
		if len(refs) > maxArtifactScan {
			return fmt.Errorf("too many image references")
		}
		return nil
	}
	var scanned int64
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		// Recovery fragments may contain a reference that never reached a complete
		// record. Refuse an uncertain scan rather than guessing what it contained.
		if filepath.Ext(path) != ".jsonl" && filepath.Ext(path) != ".bak" {
			continue
		}
		if err := checkTranscriptPath(path); err != nil {
			return report, err
		}
		f, err := os.OpenFile(path, os.O_RDONLY|metadataReadFlags, 0)
		if err != nil {
			return report, err
		}
		st, err := f.Stat()
		if err != nil {
			f.Close()
			return report, err
		}
		if !st.Mode().IsRegular() || st.Size() > maxRetentionScanBytes-scanned {
			f.Close()
			return report, fmt.Errorf("artifact reference scan exceeds size/type limit")
		}
		remaining := int64(maxRetentionScanBytes) - scanned
		var visitErr error
		end, _, torn, scanErr := scanRecords(io.LimitReader(f, remaining+1), func(line []byte, msg llm.Message) {
			if visitErr != nil {
				return
			}
			if err := ctx.Err(); err != nil {
				visitErr = err
				return
			}
			dec := json.NewDecoder(bytes.NewReader(line))
			for {
				tok, err := dec.Token()
				if err == io.EOF {
					break
				}
				if err != nil {
					visitErr = err
					return
				}
				if digest, ok := tok.(string); ok && validImageDigest(digest) {
					if visitErr = add(digest); visitErr != nil {
						return
					}
				}
			}
			visitErr = collectCheckpointImageRefs(line, msg, add)
		})
		f.Close()
		scanned += end
		if scanErr != nil {
			return report, scanErr
		}
		if visitErr != nil {
			return report, visitErr
		}
		if torn || scanned > maxRetentionScanBytes {
			return report, fmt.Errorf("artifact reference scan incomplete")
		}
	}
	base, err := os.OpenRoot(filepath.Dir(Dir()))
	if err != nil {
		return report, err
	}
	defer base.Close()
	for _, name := range []string{"blobs", filepath.Join("blobs", "sha256")} {
		st, err := base.Lstat(name)
		if os.IsNotExist(err) {
			return report, nil
		}
		if err != nil {
			return report, err
		}
		if !st.IsDir() {
			return report, fmt.Errorf("image blob directory must not be an alias")
		}
	}
	root, err := base.OpenRoot(filepath.Join("blobs", "sha256"))
	if err != nil {
		return report, err
	}
	defer root.Close()
	dir, err := root.Open(".")
	if err != nil {
		return report, err
	}
	defer dir.Close()
	// Collect and bound candidates before the first deletion.
	candidates := map[string]os.FileInfo{}
	count := 0
	for {
		batch, err := dir.ReadDir(256)
		count += len(batch)
		if count > maxArtifactScan {
			return report, fmt.Errorf("too many image blobs")
		}
		for _, entry := range batch {
			if !validImageDigest(entry.Name()) || refs[entry.Name()] {
				continue
			}
			st, err := entry.Info()
			if err != nil {
				return report, err
			}
			if st.Mode().IsRegular() && !st.ModTime().After(now.Add(-artifactRetention)) {
				candidates[entry.Name()] = st
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return report, err
		}
	}
	for name, before := range candidates {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		st, err := root.Lstat(name)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return report, err
		}
		if !st.Mode().IsRegular() || !os.SameFile(st, before) || st.ModTime() != before.ModTime() {
			continue
		}
		if err := root.Remove(name); err != nil {
			return report, err
		}
		report.DeletedBlobs++
		report.ReclaimedBytes += st.Size()
	}
	if report.DeletedBlobs > 0 {
		if err := syncRecoveryDirectory(imageBlobDir()); err != nil {
			return report, err
		}
	}

	return report, nil
}
