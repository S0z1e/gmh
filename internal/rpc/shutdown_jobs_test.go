//go:build !windows

package rpc

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"velorax/internal/app"
	"velorax/internal/session"
	"velorax/internal/tools"
)

func TestRPCShutdownStopsJobsAndSavesResults(t *testing.T) {
	for _, input := range []string{"", "{\"id\":\"quit\",\"type\":\"quit\"}\n"} {
		t.Run(input, func(t *testing.T) {
			a, runner, _ := setupTestApp(t, "auto", []fakeStep{{kind: "text", text: "unused"}})
			job, err := a.Cfg.Exec.BashBackground(context.Background(), tools.BashArgs{Command: "printf closing; exec sleep 30", Background: true})
			if err != nil {
				t.Fatal(err)
			}
			defer job.Cancel()
			if err := Run(a, runner, bytes.NewBufferString(input), io.Discard); err != nil {
				t.Fatal(err)
			}
			select {
			case <-job.Done():
			default:
				t.Fatal("RPC returned while owning a running job")
			}
			saved, err := session.Load(a.Store.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !job.Delivered() || len(saved) != 1 || saved[0].Kind != "job" {
				t.Fatalf("RPC shutdown lost its result: %+v", saved)
			}
		})
	}
}

func TestRPCQuitCanRetryFailedResultSave(t *testing.T) {
	for _, typ := range []string{"quit", "prompt"} {
		t.Run(typ, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			root := t.TempDir()
			config := `{"providers":{"mock":{"apiKey":"test","baseUrl":"https://example.invalid","api":"chat","model":"mock"}}}`
			if err := os.WriteFile(filepath.Join(root, ".velorax.json"), []byte(config), 0600); err != nil {
				t.Fatal(err)
			}
			a, err := app.Setup(app.Params{WorkspaceTrust: "trust", Root: root, Mode: "auto"})
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			job, err := a.Cfg.Exec.BashBackground(context.Background(), tools.BashArgs{Command: "printf failed; exit 7"})
			if err != nil {
				t.Fatal(err)
			}
			<-job.Done()
			parked := a.Store.Path + ".parked"
			if err := os.Rename(a.Store.Path, parked); err != nil {
				t.Fatal(err)
			}
			defer os.Rename(parked, a.Store.Path)
			d := startDriver(t, a, &app.Runner{App: a, Print: func(string, ...any) {}})
			d.waitFor("ready", time.Second)
			d.send(map[string]any{"id": "failed-quit", "type": typ, "message": "/quit"})
			reply := d.waitFor("error", time.Second)
			if reply["id"] != "failed-quit" || job.Delivered() {
				t.Fatalf("failed save was acknowledged: reply=%v delivered=%t", reply, job.Delivered())
			}
			select {
			case err := <-d.done:
				t.Fatalf("server exited before quit could be retried: %v", err)
			default:
			}
			if err := os.Rename(parked, a.Store.Path); err != nil {
				t.Fatal(err)
			}
			d.quit(t)
			saved, err := session.Load(a.Store.ID)
			if err != nil || len(saved) != 1 || !job.Delivered() {
				t.Fatalf("retry lost or duplicated result: %v %+v", err, saved)
			}
		})
	}
}

func TestRPCAbortCancelsRunningBackgroundJobs(t *testing.T) {
	a, runner, _ := setupTestApp(t, "auto", []fakeStep{
		{kind: "text", text: "slow reply", delay: 3 * time.Second},
	})
	job, err := a.Cfg.Exec.BashBackground(context.Background(), tools.BashArgs{
		Command:    "printf bg-started; exec sleep 30",
		Background: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer job.Cancel()
	// Wait for the background process to spawn before issuing RPC abort so we
	// test terminating a live OS process rather than racing pre-spawn cancellation.
	waitDeadline := time.Now().Add(3 * time.Second)
	for job.ProcessID() == 0 && time.Now().Before(waitDeadline) {
		select {
		case <-job.Done():
			t.Fatal("background job exited before RPC abort")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	pid := job.ProcessID()
	if pid <= 0 {
		t.Fatal("background job never recorded a PID before RPC abort")
	}

	d := startDriver(t, a, runner)
	defer d.quit(t)
	d.waitFor("ready", 2*time.Second)

	d.send(map[string]any{"id": "p1", "type": "prompt", "message": "wait"})
	d.waitFor("response", 2*time.Second)
	d.waitFor("turn_started", 2*time.Second)

	d.send(map[string]any{"id": "ab1", "type": "abort"})
	resp := d.waitFor("response", 5*time.Second)
	if data, _ := resp["data"].(map[string]any); data["aborted"] != true {
		t.Fatalf("abort response = %v, want aborted true", resp)
	}
	d.waitFor("agent_settled", 5*time.Second)

	select {
	case <-job.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("RPC abort did not cancel the running background job")
	}
	if syscall.Kill(pid, 0) == nil {
		t.Fatalf("background job PID %d still alive after RPC abort", pid)
	}

	// Also verify RPC abort between turns cancels a running background job.
	job2, err := a.Cfg.Exec.BashBackground(context.Background(), tools.BashArgs{
		Command:    "printf bg2-started; exec sleep 30",
		Background: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer job2.Cancel()
	d.send(map[string]any{"id": "ab2", "type": "abort"})
	_ = d.waitFor("response", 5*time.Second)
	select {
	case <-job2.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("idle RPC abort did not cancel the active session's background job")
	}
}

func TestRPCAbortCancelsInProgressBackgroundLaunch(t *testing.T) {
	for i := range 8 {
		t.Run(fmt.Sprintf("iter-%d", i), func(t *testing.T) {
			a, runner, _ := setupTestApp(t, "auto", []fakeStep{
				{kind: "tool", tool: "bash", args: map[string]any{
					"command":    "exec sleep 30",
					"background": true,
				}},
				{kind: "text", text: "done", delay: 2 * time.Second},
			})
			d := startDriver(t, a, runner)
			defer d.quit(t)
			d.waitFor("ready", 2*time.Second)

			d.send(map[string]any{"id": fmt.Sprintf("p-%d", i), "type": "prompt", "message": "run bg"})
			d.waitFor("response", 2*time.Second)
			d.waitFor("tool_start", 2*time.Second)

			// Stagger abort across the fork/publish window of the background bash tool.
			time.Sleep(time.Duration(i%4) * time.Millisecond)
			d.send(map[string]any{"id": fmt.Sprintf("ab-%d", i), "type": "abort"})
			_ = d.waitFor("response", 5*time.Second)
			d.waitFor("agent_settled", 5*time.Second)

			for _, job := range a.Cfg.Exec.Jobs() {
				defer job.Cancel()
				select {
				case <-job.Done():
				case <-time.After(3 * time.Second):
					t.Fatalf("background job %s (PID %d) escaped abort", job.ID, job.PID)
				}
				if job.PID > 0 && syscall.Kill(job.PID, 0) == nil {
					t.Fatalf("aborted job %s PID %d still alive", job.ID, job.PID)
				}
			}
		})
	}
}
