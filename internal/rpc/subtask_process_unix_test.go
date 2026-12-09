//go:build darwin || linux

package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"minimalharness/internal/session"
	"minimalharness/internal/tools"
)

func delegation(task string) fakeStep {
	return fakeStep{kind: "tool", tool: "delegate", args: map[string]any{"task": task, "context": ""}}
}

func readChildReceipt(t *testing.T, d *driver, start map[string]any, timeout time.Duration) session.SubtaskResult {
	t.Helper()
	end := d.waitFor("tool_end", timeout)
	var report session.SubtaskResult
	output, _ := end["output"].(string)
	if err := json.Unmarshal([]byte(output), &report); err != nil ||
		start["invocation_id"] == "" || end["invocation_id"] != start["invocation_id"] ||
		report.Transcript == "" || report.Transcript != start["output_file"] {
		t.Fatalf("start=%v end=%v err=%v", start, end, err)
	}
	if _, err := os.Stat(report.Transcript); err != nil {
		t.Fatal(err)
	}
	return report
}

func waitForFIFOReader(t *testing.T, path string) *os.File {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			return f
		}
		if !errors.Is(err, syscall.ENXIO) || time.Now().After(deadline) {
			t.Fatalf("waiting for plugin to enter its blocking read: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRPCStopUnresponsiveInvestigation(t *testing.T) {
	for _, action := range []string{"cancel_subtask", "abort"} {
		t.Run(action, func(t *testing.T) {
			steps := []fakeStep{
				delegation("inspect first"),
				{kind: "tool", tool: "read", args: map[string]any{"path": "stalled"}},
			}
			if action == "cancel_subtask" {
				steps = append(steps, fakeStep{kind: "text", text: "Parent continued"})
			}
			steps = append(steps, delegation("inspect again"), fakeStep{kind: "text", text: "Second finding"}, fakeStep{kind: "text", text: "Second answer"})
			t.Setenv("HARNESS_PLUGINS", "1")
			a, runner, root := setupTestApp(t, "suggest", steps, func(root string) {
				writeTestPlugin(t, root, "policy", `harness.on("tool_call", input => {
					if (input.tool === "read" && input.args.path === "stalled")
						harness.readFile("gate");
				});`)
			})
			dir := filepath.Join(root, ".agents", "plugins", "policy", "data")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			gate := filepath.Join(dir, "gate")
			if err := syscall.Mkfifo(gate, 0600); err != nil {
				t.Fatal(err)
			}
			const timeout = 10 * time.Second
			d := startDriver(t, a, runner)
			defer d.inW.Close()
			d.waitFor("ready", timeout)
			d.send(map[string]any{"type": "prompt", "id": "first", "message": "Delegate an investigation"})
			d.waitForResponse("first", timeout)
			start := d.waitFor("subtask_started", timeout)
			// Opening the write end proves the real JS host callback is in
			// its FIFO read. Keep it open and empty through settlement.
			writer := waitForFIFOReader(t, gate)
			defer writer.Close()
			stopped := time.Now()
			response := d.query(t, "stop", action, map[string]any{"invocation_id": start["invocation_id"]})
			if response["cancelled"] != true && response["aborted"] != true {
				t.Fatal(response)
			}
			// Includes RPC, transcript sync and scheduler time. Even this
			// margin is shorter than the plugin's own five-second grace.
			const bound = 2 * time.Second
			report := readChildReceipt(t, d, start, bound)
			if elapsed := time.Since(stopped); elapsed > bound || report.Status != "cancelled" || report.Reason != "forced_stop" {
				t.Fatalf("settled in %s, receipt=%+v", elapsed, report)
			}
			if _, err := writer.Write([]byte("x")); !errors.Is(err, syscall.EPIPE) {
				t.Fatalf("blocked callback still owns its FIFO: %v", err)
			}
			settled := d.waitFor("agent_settled", timeout)
			if action == "abort" && settled["reason"] != "abort" || action == "cancel_subtask" && (settled["reason"] != "end_turn" || !strings.Contains(fmt.Sprint(settled["text"]), "Parent continued")) {
				t.Fatal(settled)
			}
			d.send(map[string]any{"type": "prompt", "id": "next", "message": "Investigate again"})
			d.waitForResponse("next", timeout)
			next := d.waitFor("subtask_started", timeout)
			again := readChildReceipt(t, d, next, timeout)
			if next["invocation_id"] == start["invocation_id"] || again.Transcript == report.Transcript || again.Status != "completed" || !strings.Contains(again.Result, "Second finding") {
				t.Fatal(again)
			}
			if settled := d.waitFor("agent_settled", timeout); settled["reason"] != "end_turn" {
				t.Fatal(settled)
			}
			totals, err := a.Store.UsageTotals()
			if err != nil || totals.Attempts != len(steps) || totals.Usage.TotalTokens != 15*len(steps) || totals.RecoveryGap {
				t.Fatalf("usage=%+v err=%v", totals, err)
			}
			d.quit(t)
		})
	}
}

func TestRPCInvestigationExitWithPendingUsage(t *testing.T) {
	const timeout = 10 * time.Second
	inFlight := make(chan struct{})
	a, runner, root := setupTestApp(t, "suggest", []fakeStep{
		delegation("inspect files"), {kind: "tool", tool: "glob", args: map[string]any{"pattern": "*"}},
		{onDispatch: func(ctx context.Context) {
			close(inFlight)
			select {
			case <-ctx.Done():
			case <-time.After(timeout):
			}
		}},
		{kind: "text", text: "Parent survived"},
	})
	// A real search subprocess identifies its worker and leaves a descendant
	// in that worker's tree. Neither PID comes from the model or a test seam.
	bin := t.TempDir()
	script := "#!/bin/sh\nsleep 30 </dev/null >/dev/null 2>&1 &\nprintf '%s %s\\n' \"$PPID\" \"$!\" > pids\nprintf 't.txt\\000'\n"
	if err := os.WriteFile(filepath.Join(bin, "rg"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	d := startDriver(t, a, runner)
	defer d.inW.Close()
	d.waitFor("ready", timeout)
	d.send(map[string]any{"type": "prompt", "id": "crash", "message": "Delegate a file search"})
	d.waitForResponse("crash", timeout)
	start := d.waitFor("subtask_started", timeout)
	select {
	case <-inFlight:
	case <-time.After(timeout):
		t.Fatal("worker did not dispatch its second provider request")
	}
	pids, err := os.ReadFile(filepath.Join(root, "pids"))
	if err != nil {
		t.Fatal(err)
	}
	var worker, descendant int
	if _, err := fmt.Sscan(string(pids), &worker, &descendant); err != nil {
		t.Fatal(err)
	}
	if group, _, live := tools.ProcessIdentity(worker); !live || group != worker || worker == os.Getpid() {
		t.Fatalf("unexpected worker PID %d, group=%d live=%t", worker, group, live)
	}
	group, token, live := tools.ProcessIdentity(descendant)
	if !live || group != worker {
		t.Fatalf("search descendant %d is outside the worker group", descendant)
	}
	if err := syscall.Kill(worker, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	report := readChildReceipt(t, d, start, timeout)
	if report.Status != "failed" || report.Reason != "child_exit" {
		t.Fatal(report)
	}
	if settled := d.waitFor("agent_settled", timeout); settled["reason"] != "end_turn" || !strings.Contains(fmt.Sprint(settled["text"]), "Parent survived") {
		t.Fatal(settled)
	}
	deadline := time.Now().Add(time.Second)
	for {
		_, current, alive := tools.ProcessIdentity(descendant)
		if !alive || current != token {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("search descendant %d survived the worker", descendant)
		}
		time.Sleep(5 * time.Millisecond)
	}
	checkUsage := func(s *session.Store) {
		t.Helper()
		totals, err := s.UsageTotals()
		if err != nil || totals.Attempts != 3 || totals.Usage.TotalTokens != 45 || !totals.RecoveryGap {
			t.Fatalf("usage=%+v err=%v", totals, err)
		}
		recovery, err := s.UsageRecovery()
		if err != nil || len(recovery.Artifacts) != 1 || !strings.Contains(recovery.Artifacts[0].Path, "usage-pending-") {
			t.Fatalf("recovery=%+v err=%v", recovery, err)
		}
	}
	checkUsage(a.Store)
	id := a.Store.ID
	d.quit(t)
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := session.Open(id, session.OpenOptions{Workspace: root, Existing: true})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	checkUsage(reopened)
}
