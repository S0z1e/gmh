package session_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"minimalharness/internal/app"
	"minimalharness/internal/rpc"
	"minimalharness/internal/session"
)

func heartbeatAppParams(t *testing.T) app.Params {
	t.Helper()
	home, root := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("OPENAI_API_KEY", "test")
	config := filepath.Join(root, "config.json")
	if err := os.WriteFile(config, []byte(`{"providers":{"mock":{"apiKey":"test","baseUrl":"https://example.invalid","api":"chat","model":"mock"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	return app.Params{Root: root, SessionID: "editor", ConfigPath: config}
}

func TestIdleRPCReceivesOneHeartbeatNoticePerOutage(t *testing.T) {
	params := heartbeatAppParams(t)
	diagnostics, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	previous := os.Stderr
	os.Stderr = diagnostics
	defer func() {
		os.Stderr = previous
		diagnostics.Close()
	}()

	synctest.Test(t, func(t *testing.T) {
		recovered, refreshedAgain := make(chan struct{}), make(chan struct{})
		calls := 0
		session.BeforeHeartbeatRefresh(t, func(*os.File) error {
			calls++
			switch calls {
			case 1:
				return errors.New("first outage")
			case 2, 5:
				return errors.New("continued outage")
			case 3:
				close(recovered)
			case 4:
				return errors.New("second outage")
			case 7:
				close(refreshedAgain)
			}
			return nil
		})
		a, err := app.Setup(params)
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		// The first failure predates RPC startup. The second occurs while
		// connected and idle. No prompt or poll should be needed for either.
		select {
		case <-recovered:
		case <-time.After(time.Minute):
			t.Fatal("writer did not recover from the first outage")
		}
		synctest.Wait()
		// The queued warning must keep its originating ID across the rename.
		if err := a.RenameSession("editor", "renamed"); err != nil {
			t.Fatal(err)
		}
		in, client := io.Pipe()
		defer client.Close()
		var out bytes.Buffer
		done := make(chan error, 1)
		go func() { done <- rpc.Run(a, &app.Runner{App: a}, in, &out) }()
		select {
		case <-refreshedAgain:
		case <-time.After(2 * time.Minute):
			t.Fatal("writer stopped refreshing")
		}
		synctest.Wait()
		client.Close()
		if err := <-done; err != nil {
			t.Fatal(err)
		}

		dec := json.NewDecoder(&out)
		var ready rpc.Event
		if err := dec.Decode(&ready); err != nil || ready.Type != "ready" {
			t.Fatalf("first frame = %q, err = %v", ready.Type, err)
		}
		var sessions, causes []string
		for {
			var ev rpc.Event
			if err := dec.Decode(&ev); err == io.EOF {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			if ev.Type != "notice" || ev.Status == "info" {
				continue
			}
			if ev.TurnID != "" || ev.StepID != "" || ev.RequestID != "" || !strings.Contains(ev.Text, ev.Session) ||
				!strings.Contains(ev.Text, "heartbeat failed") || !strings.Contains(ev.Text, "retrying") {
				t.Fatalf("unexpected heartbeat notice: %+v", ev)
			}
			sessions = append(sessions, ev.Session)
			causes = append(causes, ev.Error)
		}
		if !slices.Equal(sessions, []string{"editor", "renamed"}) || !slices.Equal(causes, []string{"first outage", "second outage"}) {
			t.Fatalf("notice sessions = %q, causes = %q", sessions, causes)
		}
	})
	log, err := os.ReadFile(diagnostics.Name())
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(log, []byte("heartbeat failed")) {
		t.Fatalf("RPC warning also delivered to stderr: %s", log)
	}
}

func TestRPCDrainsHeartbeatBacklogAcrossWriterHandoffs(t *testing.T) {
	params := heartbeatAppParams(t)
	synctest.Test(t, func(t *testing.T) {
		const outages = 18
		beforeRename, beforeSwitch := make(chan struct{}), make(chan struct{})
		calls := 0
		session.BeforeHeartbeatRefresh(t, func(*os.File) error {
			calls++
			if calls <= 4*outages && calls%2 == 1 {
				return errors.New("injected outage")
			}
			if calls == 2*outages {
				close(beforeRename)
			}
			if calls == 4*outages {
				close(beforeSwitch)
			}
			return nil
		})
		a, err := app.Setup(params)
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		waitForOutages := func(done <-chan struct{}) {
			t.Helper()
			select {
			case <-done:
			case <-time.After(10 * time.Minute):
				t.Fatal("writer stopped refreshing while the backlog grew")
			}
		}
		waitForOutages(beforeRename)
		if err := a.RenameSession("editor", "renamed"); err != nil {
			t.Fatal(err)
		}
		waitForOutages(beforeSwitch)
		current, err := a.NewSession()
		if err != nil {
			t.Fatal(err)
		}

		// EOF arrives immediately, while stdout remains writable. Every
		// accepted warning must go through both live output and replay.
		var out bytes.Buffer
		if err := rpc.Run(a, &app.Runner{App: a}, strings.NewReader(""), &out); err != nil {
			t.Fatal(err)
		}
		replay, err := os.ReadFile(filepath.Join(session.Dir(), "rpc-replay", current.ID+".jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		for name, data := range map[string][]byte{"stdout": out.Bytes(), "replay": replay} {
			counts := make(map[string]int)
			dec := json.NewDecoder(bytes.NewReader(data))
			for {
				var ev rpc.Event
				if err := dec.Decode(&ev); err == io.EOF {
					break
				} else if err != nil {
					t.Fatal(err)
				}
				if ev.Type == "notice" && strings.Contains(ev.Text, "heartbeat failed") {
					counts[ev.Session]++
				}
			}
			if len(counts) != 2 || counts["editor"] != outages || counts["renamed"] != outages {
				t.Fatalf("%s warning counts = %v, want %d per writer", name, counts, outages)
			}
		}
	})
}
