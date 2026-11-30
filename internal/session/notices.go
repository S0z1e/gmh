package session

import (
	"os"
	"path/filepath"

	"minimalharness/internal/privatefile"
)

// RecordNoCostCap stores the one-time no-cost-cap notice for this session.
// A session that already has one keeps the original text.
func (s *Store) RecordNoCostCap(text string) error {
	if s == nil || text == "" {
		return nil
	}
	path := s.noCostCapPath()
	if _, err := os.Lstat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return privatefile.Write(path, []byte(text))
}

// NoCostCapText returns the notice already recorded for this session.
func (s *Store) NoCostCapText() (string, error) {
	if s == nil {
		return "", nil
	}
	data, err := os.ReadFile(s.noCostCapPath())
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (s *Store) noCostCapPath() string {
	ext := filepath.Ext(s.Path)
	return s.Path[:len(s.Path)-len(ext)] + "-no-cost-cap"
}
