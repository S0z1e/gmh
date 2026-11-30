package session

import (
	"os"
	"path/filepath"

	"minimalharness/internal/privatefile"
)

// RecordCostCapNotice stores the one-time disabled-cap notice for this
// session. A session that already has one keeps the original text.
func (s *Store) RecordCostCapNotice(text string) error {
	if s == nil || text == "" {
		return nil
	}
	path := s.costCapNoticePath()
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

// CostCapNoticeText returns the notice already recorded for this session.
func (s *Store) CostCapNoticeText() (string, error) {
	if s == nil {
		return "", nil
	}
	data, err := os.ReadFile(s.costCapNoticePath())
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (s *Store) costCapNoticePath() string {
	ext := filepath.Ext(s.Path)
	return s.Path[:len(s.Path)-len(ext)] + "-cost-cap-notice"
}
