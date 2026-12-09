package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"reflect"
	"testing"

	"minimalharness/internal/llm"
)

type interruptedRecordFile struct {
	*os.File
	shortWrite  bool
	syncErr     error
	truncateErr error
	syncs       int
}

func (f *interruptedRecordFile) Write(p []byte) (int, error) {
	if !f.shortWrite {
		return f.File.Write(p)
	}
	n, err := f.File.Write(p[:len(p)/2])
	if err == nil {
		err = io.ErrShortWrite
	}
	return n, err
}

func (f *interruptedRecordFile) Sync() error {
	if err := f.syncErr; err != nil {
		f.syncErr = nil
		return err
	}
	f.syncs++
	return f.File.Sync()
}

func (f *interruptedRecordFile) Truncate(size int64) error {
	if f.truncateErr != nil {
		return f.truncateErr
	}
	return f.File.Truncate(size)
}

func TestRejectedHistoryRecordRetry(t *testing.T) {
	task := llm.Message{Role: "user", Kind: "task", Content: "original"}
	skill := llm.Message{Role: "user", Kind: "skill", Content: "Skill demo:\nhello"}
	clear := llm.Message{Role: clearMarkerRole}
	syncErr := errors.New("injected sync failure")
	undoErr := errors.New("injected truncate failure")
	for _, tc := range []struct {
		name        string
		record      llm.Message
		writeErr    error
		rollbackErr error
		reopen      bool
	}{
		{name: "partial skill write", record: skill, writeErr: io.ErrShortWrite},
		{name: "clear sync", record: clear, writeErr: syncErr},
		{name: "skill sync", record: skill, writeErr: syncErr},
		{name: "rollback retry", record: skill, writeErr: syncErr, rollbackErr: undoErr},
		{name: "rollback on close", record: skill, writeErr: syncErr, rollbackErr: undoErr, reopen: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setTestHome(t, t.TempDir())
			store, err := New("record-retry")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { store.Close() })
			if err := store.Append(task); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(store.Path)
			if err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(tc.record)
			if err != nil {
				t.Fatal(err)
			}
			f := &interruptedRecordFile{File: store.file, truncateErr: tc.rollbackErr}
			if tc.writeErr == io.ErrShortWrite {
				f.shortWrite = true
			} else {
				f.syncErr = tc.writeErr
			}
			unlock, err := lockTranscript(store.file)
			if err != nil {
				t.Fatal(err)
			}
			err = store.appendRecord(f, data)
			unlock()
			if !errors.Is(err, tc.writeErr) {
				t.Fatalf("append returned %v, want %v", err, tc.writeErr)
			}
			if tc.rollbackErr != nil {
				if !errors.Is(err, tc.rollbackErr) {
					t.Fatalf("missing rollback error: %v", err)
				}
			} else if got, err := os.ReadFile(store.Path); err != nil || !bytes.Equal(got, before) {
				t.Fatalf("transcript after rejection = %q, %v; want %q", got, err, before)
			} else if f.syncs != 1 {
				t.Fatalf("rollback sync calls = %d, want 1", f.syncs)
			}
			if tc.reopen {
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
				reopened, err := Open(store.ID, OpenOptions{Existing: true})
				if err != nil {
					t.Fatal(err)
				}
				store = reopened
			}

			var want []llm.Message
			if tc.record.Role == clearMarkerRole {
				err = store.Clear()
			} else {
				err = store.Append(skill)
				want = []llm.Message{task, skill}
			}
			if err != nil {
				t.Fatalf("retry: %v", err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			if got, err := Load(store.ID); err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("resume after retry = %+v, %v; want %+v", got, err, want)
			}
		})
	}
}
