package rpc

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"minimalharness/internal/app"
	"minimalharness/internal/llm"
	"minimalharness/internal/session"
	"minimalharness/internal/tools"
)

type rpcCrashMeta struct {
	SessionID  string `json:"session_id"`
	LiveJobID  string `json:"live_job_id"`
	LivePID    int    `json:"live_pid"`
	LiveOutput string `json:"live_output"`
	DeadJobID  string `json:"dead_job_id"`
	DeadPID    int    `json:"dead_pid"`
	DeadOutput string `json:"dead_output"`
}

func TestRPCCrashRecoveryHelperProcess(t *testing.T) {
	if os.Getenv("GMH_RPC_CRASH_HELPER") != "1" {
		return
	}
	root := os.Getenv("GMH_HELPER_ROOT")
	releaseFile := os.Getenv("GMH_HELPER_RELEASE")

	store, err := session.Open("", session.OpenOptions{Workspace: root})
	if err != nil {
		fmt.Fprintf(os.Stderr, "session.Open failed: %v\n", err)
		os.Exit(2)
	}
	exec := &tools.Executor{
		Root:      root,
		OutputDir: store.OutputDir(),
		OutputID:  store.OutputID(),
		JobsDir:   store.JobsDir(),
	}
	exec.SwitchSession(store.ID)

	liveCmd := fmt.Sprintf("printf 'RPC-LIVE\\n'; while [ ! -f %q ]; do sleep 0.05; done; exit 0", releaseFile)
	liveJob, err := exec.BashBackground(context.Background(), tools.BashArgs{
		Command:    liveCmd,
		Background: true,
	})
	if err != nil {
		os.Exit(2)
	}
	deadJob, err := exec.BashBackground(context.Background(), tools.BashArgs{
		Command:    "printf 'RPC-DEAD\\n'; sleep 0.25; exit 2",
		Background: true,
	})
	if err != nil {
		os.Exit(2)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		data1, _ := os.ReadFile(liveJob.OutputFile)
		data2, _ := os.ReadFile(deadJob.OutputFile)
		if strings.Contains(string(data1), "RPC-LIVE") && strings.Contains(string(data2), "RPC-DEAD") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = store.Append(llm.Message{Role: "user", Content: "prior prompt"})

	meta := rpcCrashMeta{
		SessionID:  store.ID,
		LiveJobID:  liveJob.ID,
		LivePID:    liveJob.PID,
		LiveOutput: liveJob.OutputFile,
		DeadJobID:  deadJob.ID,
		DeadPID:    deadJob.PID,
		DeadOutput: deadJob.OutputFile,
	}
	line, _ := json.Marshal(meta)
	fmt.Println(string(line))
	select {}
}

func TestRPCReadyResumeAndStopRecoveredJobs(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-key")
	root := t.TempDir()
	config := `{"providers":{"mock":{"apiKey":"test","baseUrl":"https://example.invalid","api":"chat","model":"mock"}}}`
	if err := os.WriteFile(filepath.Join(root, ".harness.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	releaseFile := filepath.Join(root, "release")

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestRPCCrashRecoveryHelperProcess$")
	cmd.Env = append(os.Environ(),
		"GMH_RPC_CRASH_HELPER=1",
		"GMH_HELPER_ROOT="+root,
		"GMH_HELPER_RELEASE="+releaseFile,
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(stdout)
	if !sc.Scan() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("rpc crash helper exited early: %v", sc.Err())
	}
	var meta rpcCrashMeta
	if err := json.Unmarshal([]byte(sc.Text()), &meta); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("decode helper meta: %v", err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(releaseFile, []byte("go\n"), 0644)
		if meta.LivePID > 0 {
			if p, err := os.FindProcess(meta.LivePID); err == nil {
				_ = p.Kill()
			}
		}
		if cmd.Process != nil && cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	_ = cmd.Process.Kill()
	_ = cmd.Wait()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, _, alive := tools.ProcessIdentity(meta.DeadPID); !alive {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	a, err := app.Setup(app.Params{WorkspaceTrust: "trust", Root: root, Mode: "auto", Resume: meta.SessionID})
	if err != nil {
		t.Fatalf("Setup(Resume) failed: %v", err)
	}
	defer a.Close()

	d := startDriver(t, a, &app.Runner{App: a, Print: func(string, ...any) {}})
	defer d.quit(t)

	ready := d.waitFor("ready", 2*time.Second)
	if ready["resumed"] != true {
		t.Fatalf("ready.resumed = %v, want true", ready["resumed"])
	}
	if rm, _ := ready["resumed_message"].(string); !strings.Contains(rm, "1 running") || !strings.Contains(rm, "1 unknown") {
		t.Fatalf("ready.resumed_message = %q", rm)
	}

	// Query jobs over RPC and verify status + pid + cwd + output_file + adopted.
	d.send(map[string]any{"id": "jobs-1", "type": "jobs"})
	jobsResp := d.waitFor("response", 2*time.Second)
	dataMap := jobsResp["data"].(map[string]any)
	items := dataMap["jobs"].([]any)
	if len(items) != 2 {
		t.Fatalf("rpc jobs count = %d, want 2", len(items))
	}
	foundUnknownErr := false
	foundLiveAdopted := false
	for _, raw := range items {
		item := raw.(map[string]any)
		switch item["id"] {
		case meta.LiveJobID:
			if item["status"] == "running" && item["adopted"] == true && item["cwd"] == root && item["output_file"] == meta.LiveOutput {
				foundLiveAdopted = true
			}
		case meta.DeadJobID:
			if item["status"] == "unknown" && item["error"] != nil && item["output_file"] == meta.DeadOutput {
				foundUnknownErr = true
			}
		}
	}
	if !foundLiveAdopted || !foundUnknownErr {
		t.Fatalf("rpc jobs missing expected metadata: %+v", items)
	}

	// Bare "/jobs stop" prompt must error cleanly instead of invoking the LLM.
	d.send(map[string]any{"id": "bare-stop", "type": "prompt", "message": "/jobs stop"})
	bareErr := d.waitFor("error", 2*time.Second)
	if bareErr["id"] != "bare-stop" {
		t.Fatalf("expected error for bare /jobs stop prompt, got %v", bareErr)
	}

	// Stopping the unknown job via RPC must fail cleanly without signaling.
	d.send(map[string]any{"id": "stop-unknown", "type": "stop_job", "job_id": meta.DeadJobID})
	errResp := d.waitFor("error", 2*time.Second)
	if errResp["id"] != "stop-unknown" {
		t.Fatalf("expected error response for stopping unknown job, got %v", errResp)
	}

	// Stopping the adopted live job via slash command with trailing space must succeed.
	d.send(map[string]any{"id": "stop-live", "type": "prompt", "message": "/jobs kill " + meta.LiveJobID + " "})
	stopResp := d.waitFor("response", 2*time.Second)
	if stopResp["id"] != "stop-live" {
		t.Fatalf("expected stop-live response, got %v", stopResp)
	}

	// Check state & resume_session from a fresh session back into meta.SessionID.
	d.send(map[string]any{"id": "new-1", "type": "new_session"})
	_ = d.waitFor("response", 2*time.Second)
	d.send(map[string]any{"id": "resume-1", "type": "resume_session", "session": meta.SessionID})
	resumeResp := d.waitFor("response", 2*time.Second)
	rData := resumeResp["data"].(map[string]any)
	if rm, _ := rData["resumed_message"].(string); !strings.Contains(rm, "Recovered 2 background job(s)") {
		t.Fatalf("resume_session missing recovered summary: %v", rData)
	}
}

func TestRPCSurfacesOrphanedJobsOnFreshSession(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-key")
	root := t.TempDir()
	config := `{"providers":{"mock":{"apiKey":"test","baseUrl":"https://example.invalid","api":"chat","model":"mock"}}}`
	if err := os.WriteFile(filepath.Join(root, ".harness.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	releaseFile := filepath.Join(root, "release-rpc-orphan")

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestRPCCrashRecoveryHelperProcess$")
	cmd.Env = append(os.Environ(),
		"GMH_RPC_CRASH_HELPER=1",
		"GMH_HELPER_ROOT="+root,
		"GMH_HELPER_RELEASE="+releaseFile,
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(stdout)
	if !sc.Scan() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("rpc crash helper exited early: %v", sc.Err())
	}
	var meta rpcCrashMeta
	if err := json.Unmarshal([]byte(sc.Text()), &meta); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("decode helper meta: %v", err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(releaseFile, []byte("go\n"), 0644)
		if meta.LivePID > 0 {
			if p, err := os.FindProcess(meta.LivePID); err == nil {
				_ = p.Kill()
			}
		}
		if cmd.Process != nil && cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	_ = cmd.Process.Kill()
	_ = cmd.Wait()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, _, alive := tools.ProcessIdentity(meta.DeadPID); !alive {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Open a fresh RPC session without --resume.
	a, err := app.Setup(app.Params{WorkspaceTrust: "trust", Root: root, Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	d := startDriver(t, a, &app.Runner{App: a, Print: func(string, ...any) {}})
	defer d.quit(t)

	ready := d.waitFor("ready", 2*time.Second)
	if ready["resumed"] == true {
		t.Fatalf("fresh session ready.resumed = true, want false: %v", ready)
	}
	if notice, _ := ready["orphaned_jobs_notice"].(string); !strings.Contains(notice, meta.SessionID) {
		t.Fatalf("ready.orphaned_jobs_notice = %q, want session %s", notice, meta.SessionID)
	}

	d.send(map[string]any{"id": "jobs-orphan", "type": "jobs"})
	jobsResp := d.waitFor("response", 2*time.Second)
	dataMap := jobsResp["data"].(map[string]any)
	if notice, _ := dataMap["orphaned_jobs_notice"].(string); !strings.Contains(notice, meta.SessionID) {
		t.Fatalf("jobs response missing orphaned_jobs_notice naming %s: %v", meta.SessionID, dataMap)
	}
}

func TestRPCJobsQueryConcurrentWithSessionSwitches(t *testing.T) {
	a, runner, _ := setupTestApp(t, "auto", []fakeStep{{kind: "text", text: "unused"}})
	d := startDriver(t, a, runner)
	d.waitFor("ready", 2*time.Second)

	job, err := a.Cfg.Exec.BashBackground(context.Background(), tools.BashArgs{
		Command:    "exec sleep 30",
		Background: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer job.Cancel()

	// Hammer jobs queries on the reader goroutine while the agent goroutine
	// creates, renames, and resumes sessions (touching Store and retainedStores).
	firstID := a.Store.ID
	stopPoll := make(chan struct{})
	pollDone := make(chan struct{})
	var lastJobID string
	go func() {
		defer close(pollDone)
		for i := 0; ; i++ {
			select {
			case <-stopPoll:
				return
			default:
			}
			id := fmt.Sprintf("j-%d", i)
			lastJobID = id
			d.send(map[string]any{"id": id, "type": "jobs"})
			time.Sleep(2 * time.Millisecond)
		}
	}()
	for i := 0; i < 6; i++ {
		d.send(map[string]any{"id": fmt.Sprintf("new-%d", i), "type": "new_session"})
		time.Sleep(5 * time.Millisecond)
	}
	d.send(map[string]any{"id": "ren-1", "type": "rename_session", "name": firstID, "new": "concurrent-renamed"})
	d.send(map[string]any{"id": "res-1", "type": "resume_session", "session": "concurrent-renamed"})
	sawResume := false
	for !sawResume {
		msg := d.waitFor("response", 5*time.Second)
		if msg["id"] == "res-1" {
			sawResume = true
		}
	}
	close(stopPoll)
	<-pollDone
	if lastJobID != "" {
		// Send a final sentinel jobs query and wait until it arrives so no
		// in-flight j-* responses remain queued ahead of quit.
		d.send(map[string]any{"id": "j-sentinel", "type": "jobs"})
		for {
			msg := d.waitFor("response", 5*time.Second)
			if msg["id"] == "j-sentinel" {
				break
			}
		}
	}
	d.quit(t)
}

func TestRPCRecoveryNoticeAndUnwritableJobsDir(t *testing.T) {
	// 1. Reopen a session whose JobsDir contains a corrupt record: ready + notice event surface it.
	t.Run("corrupt job record emits notice on ready", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("OPENAI_API_KEY", "test-key")
		root := t.TempDir()
		cfg := `{"providers":{"mock":{"apiKey":"test","baseUrl":"https://example.invalid","api":"chat","model":"mock"}}}`
		if err := os.WriteFile(filepath.Join(root, ".harness.json"), []byte(cfg), 0600); err != nil {
			t.Fatal(err)
		}
		store, err := session.Open("", session.OpenOptions{Workspace: root})
		if err != nil {
			t.Fatal(err)
		}
		sessID := store.ID
		if err := os.MkdirAll(store.JobsDir(), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(store.JobsDir(), "corrupt.json"), []byte("{bad"), 0600); err != nil {
			t.Fatal(err)
		}
		_ = store.Close()

		a, err := app.Setup(app.Params{WorkspaceTrust: "trust", Root: root, Mode: "auto", Resume: sessID})
		if err != nil {
			t.Fatalf("Setup(Resume): %v", err)
		}
		defer a.Close()

		d := startDriver(t, a, &app.Runner{App: a, Print: func(string, ...any) {}})
		defer d.quit(t)

		ready := d.waitFor("ready", 2*time.Second)
		if rm, _ := ready["resumed_message"].(string); !strings.Contains(rm, "corrupt.json") {
			t.Fatalf("ready.resumed_message missing corrupt.json: %q", rm)
		}
		notice := d.waitFor("notice", 2*time.Second)
		if txt, _ := notice["text"].(string); !strings.Contains(txt, "corrupt.json") {
			t.Fatalf("expected notice event for corrupt.json, got %v", notice)
		}
	})

	// 2. Unwritable JobsDir during a turn emits RPC notice and lets the turn settle normally.
	t.Run("unwritable jobs dir emits rpc notice and turn continues", func(t *testing.T) {
		a, runner, _ := setupTestApp(t, "auto", []fakeStep{
			{kind: "tool", tool: "bash", args: map[string]any{"command": "echo rpc-ok", "background": true}},
			{kind: "text", text: "rpc done"},
			{kind: "tool", tool: "bash", args: map[string]any{"command": "echo rpc-ok-2", "background": true}},
			{kind: "text", text: "rpc done 2"},
		})
		jobsDir := a.Store.JobsDir()
		if err := os.MkdirAll(filepath.Dir(jobsDir), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(jobsDir, []byte("blocker"), 0600); err != nil {
			t.Fatal(err)
		}

		d := startDriver(t, a, runner)
		defer d.quit(t)
		d.waitFor("ready", 2*time.Second)

		d.send(map[string]any{"id": "p1", "type": "prompt", "message": "run bash"})
		var sawPersistNotice bool
		var settled map[string]any
		deadline := time.Now().Add(5 * time.Second)
		for settled == nil && time.Now().Before(deadline) {
			ev := d.next(time.Until(deadline))
			if ev["type"] == "notice" {
				if txt, _ := ev["text"].(string); strings.Contains(txt, "failed to save background job record") {
					sawPersistNotice = true
				}
			}
			if ev["type"] == "agent_settled" {
				settled = ev
			}
		}
		if !sawPersistNotice {
			t.Fatal("expected RPC notice event for failed background job record save")
		}
		if settled == nil || settled["reason"] != "end_turn" || settled["error"] != nil {
			t.Fatalf("expected turn to settle cleanly, got %v", settled)
		}
		// Even when emitted during a turn in the same session, notices must not
		// inherit turn_id / request_id / step_id from the active turn.
		d.send(map[string]any{"id": "p2", "type": "prompt", "message": "check again"})
		var sawUnstampedNotice bool
		settled2 := false
		dl2 := time.Now().Add(5 * time.Second)
		for !settled2 && time.Now().Before(dl2) {
			ev := d.next(time.Until(dl2))
			if ev["type"] == "notice" {
				if ev["turn_id"] != nil || ev["request_id"] != nil || ev["step_id"] != nil {
					t.Fatalf("notice inherited turn/request/step IDs: %v", ev)
				}
				sawUnstampedNotice = true
			}
			if ev["type"] == "agent_settled" {
				settled2 = true
			}
		}
		if !sawUnstampedNotice {
			t.Fatal("expected notice on second turn")
		}
	})

	// 3. Notice emitted before ready is buffered until after ready, and notices
	// from another retained session preserve their own session ID and audit log.
	t.Run("ready stays first and notice preserves session id across session switch", func(t *testing.T) {
		a, runner, _ := setupTestApp(t, "auto", []fakeStep{{kind: "text", text: "ok"}})
		firstSession := a.Store.ID
		firstAuditPath := a.Store.AuditPath()
		firstJobsDir := a.Store.JobsDir()
		if err := os.MkdirAll(filepath.Dir(firstJobsDir), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(firstJobsDir, []byte("blocker"), 0600); err != nil {
			t.Fatal(err)
		}
		// Start a retained job in firstSession while JobsDir is blocked; initial notice buffers.
		job, err := a.Cfg.Exec.BashBackground(context.Background(), tools.BashArgs{
			Command:    "sleep 0.2",
			Background: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer job.Cancel()

		// Switch to a second session before starting RPC driver.
		secondStore, err := a.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		secondSession := secondStore.ID
		secondAuditPath := secondStore.AuditPath()

		d := startDriver(t, a, runner)
		defer d.quit(t)

		firstFrame := d.next(2 * time.Second)
		if firstFrame["type"] != "ready" {
			t.Fatalf("first RPC stdout frame was %q, want \"ready\"", firstFrame["type"])
		}

		// Wait for the retained job from firstSession to finish and emit its finish persist failure.
		var sawFirstSessionNotice bool
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			ev := d.next(time.Until(deadline))
			if ev["type"] == "notice" && ev["session"] == firstSession {
				sawFirstSessionNotice = true
				break
			}
		}
		if !sawFirstSessionNotice {
			t.Fatalf("expected notice event tagged with originating session %q (active=%q)", firstSession, secondSession)
		}
		firstAudit, _ := os.ReadFile(firstAuditPath)
		secondAudit, _ := os.ReadFile(secondAuditPath)
		if !strings.Contains(string(firstAudit), "job_persist_error") {
			t.Fatalf("expected job_persist_error in originating session audit %s", firstAuditPath)
		}
		if strings.Contains(string(secondAudit), "job_persist_error") {
			t.Fatalf("second session audit %s unexpectedly received first session's persist error: %s", secondAuditPath, string(secondAudit))
		}
	})
}
