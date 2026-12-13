package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

const maxUndoTurns = 20

type fileSnapshot struct {
	existed bool
	mode    os.FileMode
	data    []byte
}

type turnSnapshot struct {
	files map[string]fileSnapshot // absPath -> state before first modification in this turn
}

// UndoStack records pre-modification file snapshots grouped by turn so the user
// can revert the last turn's file changes with /undo.
type UndoStack struct {
	mu      sync.Mutex
	turns   []*turnSnapshot
	current *turnSnapshot
}

// BeginTurn starts a new undo turn bucket. Empty turns are discarded when the
// next turn begins or when UndoLastTurn runs.
func (u *UndoStack) BeginTurn() {
	if u == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.flushCurrentLocked()
	u.current = &turnSnapshot{files: make(map[string]fileSnapshot)}
}

func (u *UndoStack) flushCurrentLocked() {
	if u.current != nil && len(u.current.files) > 0 {
		u.turns = append(u.turns, u.current)
		if len(u.turns) > maxUndoTurns {
			u.turns = u.turns[len(u.turns)-maxUndoTurns:]
		}
	}
	u.current = nil
}

// RecordBeforeModify captures the file's current state (or absence) if it has
// not yet been recorded in the active turn.
func (u *UndoStack) RecordBeforeModify(absPath string) {
	if u == nil || absPath == "" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.current == nil {
		u.current = &turnSnapshot{files: make(map[string]fileSnapshot)}
	}
	if _, seen := u.current.files[absPath]; seen {
		return
	}
	info, err := os.Stat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			u.current.files[absPath] = fileSnapshot{existed: false}
		}
		return
	}
	if !info.Mode().IsRegular() {
		return
	}
	data, err := os.ReadFile(absPath)
	if err != nil {
		return
	}
	u.current.files[absPath] = fileSnapshot{
		existed: true,
		mode:    info.Mode().Perm(),
		data:    data,
	}
}

// Clear drops all recorded turn snapshots (for example, when switching sessions).
func (u *UndoStack) Clear() {
	if u == nil {
		return
	}
	u.mu.Lock()
	u.turns = nil
	u.current = nil
	u.mu.Unlock()
}

// Len returns the number of undoable turns currently recorded.
func (u *UndoStack) Len() int {
	if u == nil {
		return 0
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	n := len(u.turns)
	if u.current != nil && len(u.current.files) > 0 {
		n++
	}
	return n
}

// UndoLastTurn restores all files modified in the most recent non-empty turn
// and returns the list of restored/removed absolute paths.
func (u *UndoStack) UndoLastTurn() ([]string, error) {
	if u == nil {
		return nil, fmt.Errorf("undo is not enabled")
	}
	u.mu.Lock()
	u.flushCurrentLocked()
	if len(u.turns) == 0 {
		u.mu.Unlock()
		return nil, fmt.Errorf("nothing to undo")
	}
	last := u.turns[len(u.turns)-1]
	u.turns = u.turns[:len(u.turns)-1]
	u.mu.Unlock()

	paths := make([]string, 0, len(last.files))
	for p := range last.files {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	var restored []string
	for _, p := range paths {
		snap := last.files[p]
		if !snap.existed {
			if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
				return restored, fmt.Errorf("remove %s: %w", p, err)
			}
			restored = append(restored, p)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			return restored, fmt.Errorf("mkdir for %s: %w", p, err)
		}
		mode := snap.mode
		if mode == 0 {
			mode = 0644
		}
		if err := os.WriteFile(p, snap.data, mode); err != nil {
			return restored, fmt.Errorf("restore %s: %w", p, err)
		}
		restored = append(restored, p)
	}
	return restored, nil
}
