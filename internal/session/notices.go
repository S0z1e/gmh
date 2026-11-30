package session

import (
	"encoding/json"
	"os"
	"path/filepath"

	"minimalharness/internal/privatefile"
)

// NoteOnce records text under key for this session. A key already recorded
// is left unchanged, so a later open of the same session does not repeat it.
func (s *Store) NoteOnce(key, text string) error {
	if s == nil || key == "" {
		return nil
	}
	path := s.noticesPath()
	notes, err := readNotices(path)
	if err != nil {
		return err
	}
	if _, ok := notes[key]; ok {
		return nil
	}
	notes[key] = text
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(notes)
	if err != nil {
		return err
	}
	return privatefile.Write(path, append(data, '\n'))
}

// Noted returns the text recorded for key, or "" when the key was never noted.
func (s *Store) Noted(key string) (string, error) {
	if s == nil || key == "" {
		return "", nil
	}
	notes, err := readNotices(s.noticesPath())
	if err != nil {
		return "", err
	}
	return notes[key], nil
}

func (s *Store) noticesPath() string {
	ext := filepath.Ext(s.Path)
	return s.Path[:len(s.Path)-len(ext)] + "-notices.json"
}

func readNotices(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	notes := map[string]string{}
	if len(data) == 0 {
		return notes, nil
	}
	if err := json.Unmarshal(data, &notes); err != nil {
		return nil, err
	}
	return notes, nil
}
