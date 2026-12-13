package session

import (
	"fmt"
	"strings"
	"time"
)

// SearchMatch describes one saved session matching a full-text search query.
type SearchMatch struct {
	SessionID string    `json:"session"`
	Role      string    `json:"role"`
	Snippet   string    `json:"snippet"`
	Messages  int       `json:"messages"`
	Modified  time.Time `json:"modified"`
}

const (
	defaultSearchLimit = 20
	maxSearchLimit     = 50
	snippetRadius      = 60
)

// Search performs a case-insensitive substring search across saved sessions
// (newest first), matching session IDs and message contents.
func Search(query string, limit int) ([]SearchMatch, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, fmt.Errorf("search query must not be empty")
	}
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	if limit > maxSearchLimit {
		limit = maxSearchLimit
	}
	infos, err := List()
	if err != nil {
		return nil, err
	}
	needle := strings.ToLower(q)
	var matches []SearchMatch
	for _, info := range infos {
		if len(matches) >= limit {
			break
		}
		if strings.Contains(strings.ToLower(info.ID), needle) {
			matches = append(matches, SearchMatch{
				SessionID: info.ID,
				Role:      "session",
				Snippet:   info.Preview,
				Messages:  info.Messages,
				Modified:  info.Modified,
			})
			continue
		}
		msgs, err := Load(info.ID)
		if err != nil {
			continue
		}
		for _, m := range msgs {
			if m.Role == "system" || m.Content == "" {
				continue
			}
			lower := strings.ToLower(m.Content)
			idx := strings.Index(lower, needle)
			if idx < 0 {
				continue
			}
			src := m.Content
			if len(lower) != len(m.Content) {
				src = lower
			}
			matches = append(matches, SearchMatch{
				SessionID: info.ID,
				Role:      m.Role,
				Snippet:   excerptAround(src, idx, len(needle)),
				Messages:  info.Messages,
				Modified:  info.Modified,
			})
			break
		}
	}
	return matches, nil
}

func excerptAround(text string, matchByteIdx, matchLen int) string {
	// Normalize whitespace for compact single-line preview.
	start := max(matchByteIdx-snippetRadius, 0)
	end := min(matchByteIdx+matchLen+snippetRadius, len(text))
	// Snap start/end to valid UTF-8 rune boundaries.
	for start > 0 && (text[start]&0xC0) == 0x80 {
		start--
	}
	for end < len(text) && (text[end]&0xC0) == 0x80 {
		end++
	}
	snippet := strings.Join(strings.Fields(text[start:end]), " ")
	if start > 0 {
		snippet = "…" + snippet
	}
	if end < len(text) {
		snippet += "…"
	}
	return snippet
}
