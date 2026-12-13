package session

import (
	"strings"
	"testing"

	"velorax/internal/llm"
)

func TestSearchSessions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()

	s1, err := Open("alpha-auth", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s1.Append(llm.Message{Role: "user", Content: "Fix OAuth token refresh race condition"}); err != nil {
		t.Fatal(err)
	}
	_ = s1.Close()

	s2, err := Open("beta-sql", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s2.Append(llm.Message{Role: "user", Content: "Optimize PostgreSQL index scan"}); err != nil {
		t.Fatal(err)
	}
	if err := s2.Append(llm.Message{Role: "assistant", Content: "Added composite B-tree index on user_id"}); err != nil {
		t.Fatal(err)
	}
	_ = s2.Close()

	matches, err := Search("OAUTH", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 || matches[0].SessionID != "alpha-auth" || !strings.Contains(matches[0].Snippet, "OAuth token refresh") {
		t.Fatalf("unexpected oauth matches: %+v", matches)
	}

	matches, err = Search("b-tree", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 || matches[0].SessionID != "beta-sql" || matches[0].Role != "assistant" {
		t.Fatalf("unexpected b-tree matches: %+v", matches)
	}

	if _, err := Search("   ", 10); err == nil {
		t.Fatal("expected error for empty query")
	}
}
