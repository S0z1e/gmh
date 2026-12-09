package tools

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"minimalharness/internal/checkpoint"
)

type crashHelperMeta struct {
	JobID          string `json:"job_id"`
	Started        string `json:"started"`
	OutputFile     string `json:"output_file"`
	PID            int    `json:"pid"`
	PGID           int    `json:"pgid"`
	ProcessStarted string `json:"process_started"`
	JobToken       string `json:"job_token"`
}

// TestCrashRecoveryHelperProcess is invoked in a subprocess to start real
// background work and wait indefinitely until the parent kills it with SIGKILL.
func TestCrashRecoveryHelperProcess(t *testing.T) {
	if os.Getenv("GMH_TOOLS_CRASH_HELPER") != "1" {
		return
	}
	root := os.Getenv("GMH_HELPER_ROOT")
	cwd := os.Getenv("GMH_HELPER_CWD")
	outDir := os.Getenv("GMH_HELPER_OUTDIR")
	jobsDir := os.Getenv("GMH_HELPER_JOBSDIR")
	outputID := os.Getenv("GMH_HELPER_OUTID")
	command := os.Getenv("GMH_HELPER_CMD")
	waitMarker := os.Getenv("GMH_HELPER_WAIT_TEXT")
	foreground := os.Getenv("GMH_HELPER_FOREGROUND") == "1"

	e := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outputID,
		JobsDir:   jobsDir,
	}
	if bwrap := os.Getenv("GMH_HELPER_BWRAP"); bwrap != "" {
		e.Sandbox, e.BwrapPath = true, bwrap
	}
	if os.Getenv("GMH_HELPER_BEFORE_PUBLISH") == "1" {
		e.beforeJobPublish = func() {
			fmt.Println("{}")
			select {}
		}
	}
	var (
		job *Job
		err error
	)
	if foreground {
		job, err = e.BashForeground(context.Background(), BashArgs{
			Command: command,
			Cwd:     cwd,
		})
	} else {
		job, err = e.BashBackground(context.Background(), BashArgs{
			Command:    command,
			Cwd:        cwd,
			Background: true,
		})
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "helper Bash start failed: %v\n", err)
		os.Exit(2)
	}
	if waitMarker != "" && job.OutputFile != "" {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			data, err := os.ReadFile(job.OutputFile)
			if err == nil && strings.Contains(string(data), waitMarker) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	snap := job.Snapshot()
	meta := crashHelperMeta{
		JobID:          snap.ID,
		Started:        snap.Started.UTC().Format(time.RFC3339Nano),
		OutputFile:     snap.OutputFile,
		PID:            snap.Identity.PID,
		PGID:           snap.Identity.PGID,
		ProcessStarted: snap.Identity.StartToken,
		JobToken:       job.JobToken,
	}
	enc, _ := json.Marshal(meta)
	fmt.Println(string(enc))
	select {}
}

func spawnCrashHelper(t *testing.T, env map[string]string) (*exec.Cmd, crashHelperMeta) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestCrashRecoveryHelperProcess$")
	cmd.Env = append(os.Environ(), "GMH_TOOLS_CRASH_HELPER=1")
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("crash helper produced no metadata line: %v", scanner.Err())
	}
	var meta crashHelperMeta
	if err := json.Unmarshal([]byte(scanner.Text()), &meta); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("decode crash helper metadata: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil && cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		if id := (ProcessIdentityInfo{PID: meta.PID, PGID: meta.PGID, StartToken: meta.ProcessStarted}); id.Valid() {
			proof := processGroupProof{Leader: id, JobToken: meta.JobToken}
			if err := stopVerifiedProcessGroupWithProof(proof); errors.Is(err, os.ErrProcessDone) {
				_ = stopAdoptedProcessGroupAfterExit(proof)
			}
		}
	})
	return cmd, meta
}

func TestCrashRecoveryAdoptsLiveProcess(t *testing.T) {
	root := t.TempDir()
	workDir := filepath.Join(root, "work")
	if err := os.MkdirAll(workDir, 0755); err != nil {
		t.Fatal(err)
	}
	sessionBase := t.TempDir()
	outID := "sess-live-1"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	releaseFile := filepath.Join(workDir, "release")
	doneFile := filepath.Join(workDir, "finished.txt")

	helperCmd, meta := spawnCrashHelper(t, map[string]string{
		"GMH_HELPER_ROOT":      root,
		"GMH_HELPER_CWD":       "work",
		"GMH_HELPER_OUTDIR":    outDir,
		"GMH_HELPER_JOBSDIR":   jobsDir,
		"GMH_HELPER_OUTID":     outID,
		"GMH_HELPER_WAIT_TEXT": "BEFORE-CRASH",
		"GMH_HELPER_CMD": fmt.Sprintf(
			"printf 'BEFORE-CRASH\\n'; while [ ! -f %q ]; do sleep 0.05; done; printf 'AFTER-CRASH\\n' > %q; exit 7",
			releaseFile, doneFile,
		),
	})

	if meta.PID <= 0 || meta.ProcessStarted == "" {
		t.Fatalf("expected valid process identity before crash, got %+v", meta)
	}
	// Simulate sudden harness crash (SIGKILL): no CloseJobs or normal exit runs.
	if err := helperCmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helperCmd.Wait()

	if _, tok, alive := ProcessIdentity(meta.PID); !alive || tok != meta.ProcessStarted {
		t.Fatalf("background process did not survive harness crash cleanly: alive=%t tok=%q want=%q", alive, tok, meta.ProcessStarted)
	}

	recoveredExec := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
	}
	recoveredExec.SwitchSession(outID)
	defer recoveredExec.CloseJobs(context.Background())

	// Concurrent calls to RecoverSessionJobs must only adopt and monitor once.
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	results := make(chan []RecoveredJob, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := recoveredExec.RecoverSessionJobs(outID, nil, nil, nil)
			errs <- err
			results <- r
		}()
	}
	wg.Wait()
	close(errs)
	close(results)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent RecoverSessionJobs failed: %v", err)
		}
	}
	var recovered []RecoveredJob
	for r := range results {
		recovered = r
		if len(r) != 1 {
			t.Fatalf("concurrent recovered %d jobs, want 1: %+v", len(r), r)
		}
	}
	rj := recovered[0]
	if rj.Status != JobRunning || !rj.Adopted || rj.PID != meta.PID || rj.Cwd != workDir || rj.OutputFile != meta.OutputFile {
		t.Fatalf("unexpected recovered job metadata: %+v", rj)
	}
	if !strings.Contains(rj.Reason, "pipe closed") {
		t.Fatalf("expected explicit pipe-closure notice in Reason, got %q", rj.Reason)
	}

	// Output file access via Read remains intact after adoption.
	readRes, err := recoveredExec.Dispatch(context.Background(), "read", fmt.Sprintf(`{"path":%q}`, meta.OutputFile))
	if err != nil {
		t.Fatalf("Read recovered OutputFile failed: %v", err)
	}
	if !strings.Contains(readRes.Text, "BEFORE-CRASH") {
		t.Fatalf("recovered output file missing pre-crash text: %q", readRes.Text)
	}

	// Subsequent background jobs advance sequence past recovered IDs without collision.
	second, err := recoveredExec.BashBackground(context.Background(), BashArgs{Command: "printf next-job"})
	if err != nil {
		t.Fatal(err)
	}
	<-second.Done()
	if second.ID == meta.JobID || second.ID != "bg-2" {
		t.Fatalf("second job ID = %q, want bg-2 (must not collide with %q)", second.ID, meta.JobID)
	}

	// Release the adopted background job and observe real completion.
	if err := os.WriteFile(releaseFile, []byte("go\n"), 0644); err != nil {
		t.Fatal(err)
	}
	adoptedJob := recoveredExec.Jobs()[0]
	select {
	case <-adoptedJob.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for adopted job exit")
	}
	if adoptedJob.Status() != JobDone {
		t.Fatalf("adopted job status = %q, want done", adoptedJob.Status())
	}
	res, ok := adoptedJob.Result()
	if !ok {
		t.Fatal("adopted job Result ok = false after completion")
	}
	if !strings.Contains(res.Output, "pipe closed") {
		t.Fatalf("adopted completion output missing pipe closure notice: %q", res.Output)
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		if res.ExitCodeUnknown || res.ExitCode != 7 {
			t.Fatalf("%s adopted job result = %+v, want exit 7", runtime.GOOS, res)
		}
	}
	marker, err := os.ReadFile(doneFile)
	if err != nil || !strings.Contains(string(marker), "AFTER-CRASH") {
		t.Fatalf("adopted job did not finish post-crash work cleanly: err=%v data=%q", err, marker)
	}
}

func TestCrashRecoveryForegroundBeforeDetachAndForgetCleanup(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-fg-1"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	releaseFile := filepath.Join(root, "release-fg")

	helperCmd, meta := spawnCrashHelper(t, map[string]string{
		"GMH_HELPER_ROOT":       root,
		"GMH_HELPER_OUTDIR":     outDir,
		"GMH_HELPER_JOBSDIR":    jobsDir,
		"GMH_HELPER_OUTID":      outID,
		"GMH_HELPER_FOREGROUND": "1",
		"GMH_HELPER_WAIT_TEXT":  "FG-BEFORE",
		"GMH_HELPER_CMD":        fmt.Sprintf("printf 'FG-BEFORE\\n'; while [ ! -f %q ]; do sleep 0.05; done; exit 0", releaseFile),
	})
	if err := helperCmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helperCmd.Wait()

	recoveredExec := &Executor{Root: root, OutputDir: outDir, OutputID: outID, JobsDir: jobsDir}
	recoveredExec.SwitchSession(outID)
	defer recoveredExec.CloseJobs(context.Background())

	recovered, err := recoveredExec.RecoverSessionJobs(outID, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(recovered) != 1 || recovered[0].Status != JobRunning || !recovered[0].Adopted {
		t.Fatalf("expected interrupted foreground job to be adopted on reopen, got %+v", recovered)
	}

	// Also verify CloseJobs synchronously signals the adopted process group before returning.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := recoveredExec.CloseJobs(ctx); err != nil {
		t.Fatalf("CloseJobs on adopted job failed: %v", err)
	}
	if _, _, alive := ProcessIdentity(meta.PID); alive {
		t.Fatalf("adopted process %d still alive after CloseJobs returned", meta.PID)
	}

	// Verify ForgetJob removes transient foreground sidecars completely.
	e2 := &Executor{Root: root, OutputDir: outDir, OutputID: outID, JobsDir: t.TempDir()}
	fgJob, err := e2.BashForeground(context.Background(), BashArgs{Command: "printf fast"})
	if err != nil {
		t.Fatal(err)
	}
	<-fgJob.Done()
	e2.ForgetJob(fgJob)
	left, err := loadPersistedJobs(e2.JobsDir)
	if err != nil || len(left) != 0 {
		t.Fatalf("ForgetJob left persisted records: err=%v left=%+v", err, left)
	}
}

func TestCrashRecoveryDeadProcessBecomesUnknown(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-dead-1"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")

	helperCmd, meta := spawnCrashHelper(t, map[string]string{
		"GMH_HELPER_ROOT":      root,
		"GMH_HELPER_OUTDIR":    outDir,
		"GMH_HELPER_JOBSDIR":   jobsDir,
		"GMH_HELPER_OUTID":     outID,
		"GMH_HELPER_WAIT_TEXT": "DEAD-PARTIAL",
		"GMH_HELPER_CMD":       "printf 'DEAD-PARTIAL\\n'; sleep 0.25; kill -KILL \"$$\"",
	})
	if err := helperCmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helperCmd.Wait()

	// Wait until the exited background process is fully gone from the process table.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, _, alive := ProcessIdentity(meta.PID); !alive {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	recoveredExec := &Executor{Root: root, OutputDir: outDir, OutputID: outID, JobsDir: jobsDir}
	recoveredExec.SwitchSession(outID)
	defer recoveredExec.CloseJobs(context.Background())

	startedAt, err := time.Parse(time.RFC3339Nano, meta.Started)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := recoveredExec.RecoverSessionJobs(outID, []checkpoint.Job{{
		ID:             meta.JobID,
		Started:        startedAt,
		Command:        "printf 'DEAD-PARTIAL\\n'; sleep 0.25; kill -KILL \"$$\"",
		Cwd:            root,
		OutputFile:     meta.OutputFile,
		OutputID:       outID,
		PID:            meta.PID,
		PGID:           meta.PGID,
		ProcessStarted: meta.ProcessStarted,
		Status:         checkpoint.Running,
	}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(recovered) != 1 || recovered[0].Status != JobUnknown || recovered[0].Adopted {
		t.Fatalf("expected single unknown non-adopted job, got %+v", recovered)
	}
	// The job is already in this registry. Another recovery must report that
	// same object and must not create a second writer for its record.
	first := recoveredExec.Jobs()[0]
	again, err := recoveredExec.RecoverSessionJobs(outID, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 1 || again[0].ID != recovered[0].ID || again[0].Status != JobUnknown {
		t.Fatalf("second recovery = %+v, want the same unknown job", again)
	}
	jobs := recoveredExec.Jobs()
	if len(jobs) != 1 || jobs[0] != first {
		t.Fatalf("second recovery replaced the live job: %d jobs, same=%v", len(jobs), len(jobs) == 1 && jobs[0] == first)
	}

	job := jobs[0]
	if job.Status() != JobUnknown {
		t.Fatalf("job.Status() = %q, want unknown", job.Status())
	}
	if _, err := recoveredExec.StopJob(job.ID); err == nil {
		t.Fatal("StopJob on unknown job should refuse explicitly")
	}
	readRes, err := recoveredExec.Dispatch(context.Background(), "read", fmt.Sprintf(`{"path":%q}`, meta.OutputFile))
	if err != nil || !strings.Contains(readRes.Text, "DEAD-PARTIAL") {
		t.Fatalf("expected readable partial output for unknown job, err=%v text=%q", err, readRes.Text)
	}
}

func TestCrashRecoveryRefusesReusedPID(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-reuse-1"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	if err := os.MkdirAll(outDir, 0700); err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(outDir, "bash-reused.log")
	if err := os.WriteFile(outFile, []byte("old-output\n"), 0600); err != nil {
		t.Fatal(err)
	}

	// Start an unrelated live process whose PID collides with a persisted job.
	unrelated := exec.CommandContext(t.Context(), "sleep", "30")
	configureProcess(unrelated)
	if err := unrelated.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if unrelated.Process != nil {
			_ = stopBashProcessGroup(unrelated)
			_ = unrelated.Wait()
		}
	})
	unrelatedPID := unrelated.Process.Pid
	pgid, realToken, alive := ProcessIdentity(unrelatedPID)
	if !alive || realToken == "" {
		t.Fatalf("unrelated process %d not inspectable: pgid=%d tok=%q alive=%t", unrelatedPID, pgid, realToken, alive)
	}

	oldStartToken := realToken + "-previous-incarnation"
	if err := savePersistedJob(jobsDir, PersistedJob{
		ID:             "bg-1",
		Started:        time.Now().Add(-time.Minute),
		Command:        "touch side-effect",
		Cwd:            root,
		OutputFile:     outFile,
		OutputID:       outID,
		PID:            unrelatedPID,
		PGID:           pgid,
		ProcessStarted: oldStartToken,
		Status:         JobRunning,
	}); err != nil {
		t.Fatal(err)
	}

	exec2 := &Executor{Root: root, OutputDir: outDir, OutputID: outID, JobsDir: jobsDir}
	exec2.SwitchSession(outID)

	recovered, err := exec2.RecoverSessionJobs(outID, nil, nil, nil)
	if err != nil {
		t.Fatalf("RecoverSessionJobs failed: %v", err)
	}
	if len(recovered) != 1 || recovered[0].Status != JobUnknown || recovered[0].Adopted {
		t.Fatalf("expected PID reuse rejection -> unknown, got %+v", recovered)
	}
	if !strings.Contains(strings.ToLower(recovered[0].Reason), "mismatch") {
		t.Fatalf("expected mismatch explanation in reason, got %q", recovered[0].Reason)
	}

	job := exec2.Jobs()[0]
	job.Cancel()
	if _, err := exec2.StopJob("bg-1"); err == nil {
		t.Fatal("StopJob should refuse reused-PID unknown job")
	}
	if err := exec2.CloseJobs(context.Background()); err != nil {
		t.Fatalf("CloseJobs failed on unknown job: %v", err)
	}

	// Critical safety invariant: the unrelated process MUST STILL BE ALIVE.
	_, afterToken, stillAlive := ProcessIdentity(unrelatedPID)
	if !stillAlive || afterToken != realToken {
		t.Fatalf("unrelated process PID %d was killed or altered! alive=%t tok=%q want=%q", unrelatedPID, stillAlive, afterToken, realToken)
	}
}

func TestCrashRecoveryFailClosedSecurity(t *testing.T) {
	t.Run("rejects symlink in jobs dir", func(t *testing.T) {
		root := t.TempDir()
		sessionBase := t.TempDir()
		outID := "sess-sym"
		outDir := filepath.Join(sessionBase, outID, "bash-output")
		jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
		if err := os.MkdirAll(jobsDir, 0700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "outside.json")
		if err := os.WriteFile(target, []byte(`{}`), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(jobsDir, "bg-1-0001.json")); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		exec := &Executor{Root: root, OutputDir: outDir, OutputID: outID, JobsDir: jobsDir}
		if _, err := exec.RecoverSessionJobs(outID, nil, nil, nil); err == nil {
			t.Fatal("expected symlink inside JobsDir to fail closed")
		}
	})

	t.Run("strips foreign output file path", func(t *testing.T) {
		root := t.TempDir()
		sessionBase := t.TempDir()
		outID := "sess-foreign"
		outDir := filepath.Join(sessionBase, outID, "bash-output")
		jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
		secretFile := filepath.Join(t.TempDir(), "bash-secret.log")
		if err := os.WriteFile(secretFile, []byte("SECRET"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := savePersistedJob(jobsDir, PersistedJob{
			ID:         "bg-1",
			Started:    time.Now(),
			Command:    "echo hi",
			Cwd:        root,
			OutputFile: secretFile,
			OutputID:   outID,
			Status:     JobDone,
		}); err != nil {
			t.Fatal(err)
		}
		exec := &Executor{Root: root, OutputDir: outDir, OutputID: outID, JobsDir: jobsDir}
		exec.SwitchSession(outID)
		recovered, err := exec.RecoverSessionJobs(outID, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(recovered) != 1 || recovered[0].OutputFile != "" {
			t.Fatalf("expected foreign OutputFile to be stripped, got %+v", recovered)
		}
		if _, err := exec.Dispatch(context.Background(), "read", fmt.Sprintf(`{"path":%q}`, secretFile)); err == nil {
			t.Fatal("Read must not gain access to foreign OutputFile")
		}
	})

	t.Run("empty OutputDir fails closed on output paths", func(t *testing.T) {
		secretDir := t.TempDir()
		secretFile := filepath.Join(secretDir, "bash-secret.log")
		if err := os.WriteFile(secretFile, []byte("TOP-SECRET"), 0600); err != nil {
			t.Fatal(err)
		}
		if validRecoveredOutputPath(secretFile, "", "", "") {
			t.Fatal("validRecoveredOutputPath must return false when exec OutputDir is empty")
		}
		exec := &Executor{Root: t.TempDir(), JobsDir: t.TempDir()}
		exec.SwitchSession("s-no-out")
		_ = savePersistedJob(exec.JobsDir, PersistedJob{
			ID:         "bg-1",
			Started:    time.Now(),
			Command:    "echo hi",
			Cwd:        exec.Root,
			OutputFile: secretFile,
			Status:     JobDone,
			Error:      "failed without code",
		})
		recovered, err := exec.RecoverSessionJobs("s-no-out", nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(recovered) != 1 || recovered[0].OutputFile != "" {
			t.Fatalf("expected empty OutputFile when exec OutputDir unset, got %+v", recovered)
		}
		// Done without ExitCode must report ExitCodeUnknown rather than 0.
		snap := exec.Jobs()[0].Snapshot()
		if !snap.Result.ExitCodeUnknown {
			t.Fatalf("expected ExitCodeUnknown=true when ExitCode is nil, got %+v", snap.Result)
		}
	})
}

func spawnLiveSleepGroup(t *testing.T, cmdStr string) (int, int, string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "bash", "-c", cmdStr)
	configureProcess(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	pgid := processGroupID(pid)
	_, startToken, alive := ProcessIdentity(pid)
	if !alive || startToken == "" {
		_ = killProcessTree(cmd)
		_ = cmd.Wait()
		t.Fatalf("spawned process %d not inspectable", pid)
	}
	t.Cleanup(func() {
		_ = killProcessTree(cmd)
		_ = cmd.Wait()
	})
	return pid, pgid, startToken
}

func TestCrashRecoveryAdoptedShortDeadlineEnforced(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-deadline-short"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	if err := os.MkdirAll(outDir, 0700); err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(outDir, "bash-1.log")
	if err := os.WriteFile(outFile, []byte("started\n"), 0600); err != nil {
		t.Fatal(err)
	}

	childPIDFile := filepath.Join(root, "child.pid")
	cmd := exec.CommandContext(t.Context(), "bash", "-c", fmt.Sprintf("sleep 30 & echo $! > %q; wait", childPIDFile))
	configureProcess(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = killProcessTree(cmd)
	})
	pid := cmd.Process.Pid
	pgid := processGroupID(pid)
	_, startToken, alive := ProcessIdentity(pid)
	if !alive || startToken == "" {
		t.Fatalf("process %d not inspectable", pid)
	}
	var childPID int
	waitChild := time.Now().Add(3 * time.Second)
	for time.Now().Before(waitChild) {
		if data, err := os.ReadFile(childPIDFile); err == nil {
			if p, perr := strconv.Atoi(strings.TrimSpace(string(data))); perr == nil && p > 0 {
				childPID = p
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if childPID == 0 {
		t.Fatal("background child pid not written")
	}
	t.Cleanup(func() {
		if p, err := os.FindProcess(childPID); err == nil {
			_ = p.Kill()
		}
	})

	started := time.Now().Add(-500 * time.Millisecond)
	deadline := time.Now().Add(500 * time.Millisecond)
	if err := savePersistedJob(jobsDir, PersistedJob{
		ID:             "bg-1",
		InvocationID:   "inv-adopted",
		ToolCallID:     "call-adopted",
		Started:        started,
		Deadline:       deadline,
		Command:        "sleep 30",
		Cwd:            root,
		OutputFile:     outFile,
		OutputID:       outID,
		PID:            pid,
		PGID:           pgid,
		ProcessStarted: startToken,
		Status:         JobRunning,
	}); err != nil {
		t.Fatal(err)
	}

	exec2 := &Executor{Root: root, OutputDir: outDir, OutputID: outID, JobsDir: jobsDir}
	var completion AuditEntry
	exec2.SetAudit(func(entry AuditEntry) {
		if entry.Kind == AuditKindBash {
			completion = entry
		}
	})
	exec2.SwitchSession(outID)
	defer exec2.CloseJobs(context.Background())

	recovered, err := exec2.RecoverSessionJobs(outID, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(recovered) != 1 || recovered[0].Status != JobRunning || !recovered[0].Adopted {
		t.Fatalf("expected adopted running job, got %+v", recovered)
	}
	job := exec2.Jobs()[0]
	if !job.Snapshot().Deadline.Equal(deadline) {
		t.Fatalf("adopted deadline = %v, want %v", job.Snapshot().Deadline, deadline)
	}

	// Simulate a second crash check: the persisted record must retain the exact deadline.
	persisted, err := loadPersistedJobs(jobsDir)
	if err != nil || len(persisted) != 1 || !persisted[0].Deadline.Equal(deadline) {
		t.Fatalf("persisted deadline after adoption = %+v, err=%v, want %v", persisted, err, deadline)
	}

	select {
	case <-job.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("adopted job was not stopped when persisted deadline expired")
	}
	select {
	case <-waitDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed-out adopted process did not exit")
	}
	res, ok := job.Result()
	if !ok || !IsTimeout(res.Err) {
		t.Fatalf("adopted deadline result = %+v (ok=%t), want timeoutError", res, ok)
	}
	want := AuditClassification{Kind: AuditKindBash, Disposition: AuditDispositionTimedOut, OutcomeSource: AuditSourceTimeout, InvocationID: "inv-adopted", ToolCallID: "call-adopted"}
	if completion.Classify() != want || completion.ExitCode != -1 || completion.Error != res.Err.Error() {
		t.Fatalf("adopted deadline audit = %+v, want %+v and error %v", completion, want, res.Err)
	}
	pollDead := time.Now().Add(3 * time.Second)
	for time.Now().Before(pollDead) {
		if _, _, childAlive := ProcessIdentity(childPID); !childAlive {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, _, childAlive := ProcessIdentity(childPID); childAlive {
		t.Fatalf("child pid %d survived adopted job deadline timeout", childPID)
	}
}

func TestCrashRecoveryExpiredDeadlineStoppedOnAdoption(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-deadline-expired"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	if err := os.MkdirAll(outDir, 0700); err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(outDir, "bash-1.log")
	if err := os.WriteFile(outFile, []byte("ran before crash\n"), 0600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), "bash", "-c", "sleep 30")
	configureProcess(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	t.Cleanup(func() { _ = killProcessTree(cmd) })

	pid := cmd.Process.Pid
	pgid := processGroupID(pid)
	_, startToken, alive := ProcessIdentity(pid)
	if !alive || startToken == "" {
		t.Fatalf("process %d not inspectable", pid)
	}

	// Also spawn an explicitly unlimited job that started >2h ago; it must stay running.
	unlimCmd := exec.CommandContext(t.Context(), "bash", "-c", "sleep 30")
	configureProcess(unlimCmd)
	if err := unlimCmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = killProcessTree(unlimCmd)
		_ = unlimCmd.Wait()
	})
	unlimPID := unlimCmd.Process.Pid
	unlimPGID := processGroupID(unlimPID)
	_, unlimToken, unlimAlive := ProcessIdentity(unlimPID)
	if !unlimAlive || unlimToken == "" {
		t.Fatalf("unlimited process %d not inspectable", unlimPID)
	}

	if err := savePersistedJob(jobsDir, PersistedJob{
		ID:             "bg-1",
		Started:        time.Now().Add(-5 * time.Minute),
		Deadline:       time.Now().Add(-1 * time.Minute),
		Command:        "sleep 30",
		Cwd:            root,
		OutputFile:     outFile,
		OutputID:       outID,
		PID:            pid,
		PGID:           pgid,
		ProcessStarted: startToken,
		Status:         JobRunning,
	}); err != nil {
		t.Fatal(err)
	}
	if err := savePersistedJob(jobsDir, PersistedJob{
		ID:             "bg-2",
		Started:        time.Now().Add(-3 * time.Hour),
		Unlimited:      true,
		Command:        "sleep 30",
		Cwd:            root,
		OutputID:       outID,
		PID:            unlimPID,
		PGID:           unlimPGID,
		ProcessStarted: unlimToken,
		Status:         JobRunning,
	}); err != nil {
		t.Fatal(err)
	}

	exec2 := &Executor{Root: root, OutputDir: outDir, OutputID: outID, JobsDir: jobsDir}
	exec2.SwitchSession(outID)
	defer exec2.CloseJobs(context.Background())

	recovered, err := exec2.RecoverSessionJobs(outID, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(recovered) != 2 {
		t.Fatalf("recovered len = %d, want 2: %+v", len(recovered), recovered)
	}
	var expiredRJ, unlimRJ RecoveredJob
	for _, rj := range recovered {
		if rj.ID == "bg-1" {
			expiredRJ = rj
		} else if rj.ID == "bg-2" {
			unlimRJ = rj
		}
	}
	if expiredRJ.Status != JobDone || !expiredRJ.Adopted || !strings.Contains(expiredRJ.Reason, "exceeded deadline") {
		t.Fatalf("expired job not stopped on adoption with clear recovery note: %+v", expiredRJ)
	}
	if unlimRJ.Status != JobRunning || !unlimRJ.Adopted {
		t.Fatalf("unlimited job should stay running on adoption: %+v", unlimRJ)
	}
	select {
	case <-waitDone:
	case <-time.After(3 * time.Second):
		t.Fatal("expired process was not killed during RecoverSessionJobs")
	}
	if _, _, stillAlive := ProcessIdentity(pid); stillAlive {
		t.Fatalf("expired PID %d still alive after adoption", pid)
	}
	res, ok := exec2.Jobs()[0].Result()
	if expiredJob := exec2.registry().Get("bg-1"); expiredJob == nil {
		t.Fatal("missing bg-1")
	} else {
		res, ok = expiredJob.Result()
		if !ok || !IsTimeout(res.Err) || !strings.Contains(res.Output, "exceeded deadline") {
			t.Fatalf("expired job result = %+v (ok=%t), want timeoutError + recovery note", res, ok)
		}
	}
}

func TestCrashRecoveryLegacyRecordWithoutDeadlineUsesDefaultLifetime(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-legacy-deadline"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")

	// Case 1: recent legacy record without Deadline -> Deadline = Started + DefaultBackgroundMaxLifetime.
	cmd1 := exec.CommandContext(t.Context(), "bash", "-c", "sleep 30")
	configureProcess(cmd1)
	if err := cmd1.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = killProcessTree(cmd1)
		_ = cmd1.Wait()
	})
	pid1 := cmd1.Process.Pid
	pgid1 := processGroupID(pid1)
	_, tok1, alive1 := ProcessIdentity(pid1)
	if !alive1 {
		t.Fatalf("process %d not alive", pid1)
	}
	started1 := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)

	// Case 2: old legacy record (> DefaultBackgroundMaxLifetime ago) -> stopped on adoption.
	cmd2 := exec.CommandContext(t.Context(), "bash", "-c", "sleep 30")
	configureProcess(cmd2)
	if err := cmd2.Start(); err != nil {
		t.Fatal(err)
	}
	waitDone2 := make(chan error, 1)
	go func() { waitDone2 <- cmd2.Wait() }()
	t.Cleanup(func() { _ = killProcessTree(cmd2) })
	pid2 := cmd2.Process.Pid
	pgid2 := processGroupID(pid2)
	_, tok2, alive2 := ProcessIdentity(pid2)
	if !alive2 {
		t.Fatalf("process %d not alive", pid2)
	}
	started2 := time.Now().Add(-(DefaultBackgroundMaxLifetime + time.Minute)).UTC().Truncate(time.Second)

	if err := savePersistedJob(jobsDir, PersistedJob{
		ID:             "bg-1",
		Started:        started1,
		Command:        "sleep 30",
		Cwd:            root,
		OutputID:       outID,
		PID:            pid1,
		PGID:           pgid1,
		ProcessStarted: tok1,
		Status:         JobRunning,
	}); err != nil {
		t.Fatal(err)
	}
	if err := savePersistedJob(jobsDir, PersistedJob{
		ID:             "bg-2",
		Started:        started2,
		Command:        "sleep 30",
		Cwd:            root,
		OutputID:       outID,
		PID:            pid2,
		PGID:           pgid2,
		ProcessStarted: tok2,
		Status:         JobRunning,
	}); err != nil {
		t.Fatal(err)
	}

	exec2 := &Executor{Root: root, OutputDir: outDir, OutputID: outID, JobsDir: jobsDir}
	exec2.SwitchSession(outID)
	defer exec2.CloseJobs(context.Background())

	recovered, err := exec2.RecoverSessionJobs(outID, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(recovered) != 2 {
		t.Fatalf("recovered len = %d, want 2", len(recovered))
	}
	j1 := exec2.registry().Get("bg-1")
	if j1 == nil || j1.Status() != JobRunning {
		t.Fatalf("recent legacy job = %v, want running", j1)
	}
	wantDeadline := started1.Add(DefaultBackgroundMaxLifetime)
	if !j1.Snapshot().Deadline.Equal(wantDeadline) {
		t.Fatalf("legacy job deadline = %v, want %v", j1.Snapshot().Deadline, wantDeadline)
	}
	j2 := exec2.registry().Get("bg-2")
	if j2 == nil || j2.Status() != JobDone {
		t.Fatalf("expired legacy job status = %v, want done", j2)
	}
	select {
	case <-waitDone2:
	case <-time.After(3 * time.Second):
		t.Fatal("expired legacy job process was not stopped on adoption")
	}
}

func TestCrashRecoveryWaitErrorKeepsJobRunningAndStoppable(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-wait-err"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	if err := os.MkdirAll(outDir, 0700); err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(outDir, "bash-wait.log")
	if err := os.WriteFile(outFile, []byte("wait-err-log\n"), 0600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), "bash", "-c", "sleep 30")
	configureProcess(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	t.Cleanup(func() { _ = killProcessTree(cmd) })

	pid := cmd.Process.Pid
	pgid := processGroupID(pid)
	_, startToken, alive := ProcessIdentity(pid)
	if !alive {
		t.Fatalf("process %d not alive", pid)
	}
	if err := savePersistedJob(jobsDir, PersistedJob{
		ID:             "bg-1",
		Started:        time.Now().Add(-time.Second),
		Deadline:       time.Now().Add(time.Minute),
		Command:        "sleep 30",
		Cwd:            root,
		OutputFile:     outFile,
		OutputID:       outID,
		PID:            pid,
		PGID:           pgid,
		ProcessStarted: startToken,
		Status:         JobRunning,
	}); err != nil {
		t.Fatal(err)
	}

	waitCalled := make(chan struct{})
	exec2 := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		waitAdopted: func(ctx context.Context, id ProcessIdentityInfo) (int, bool, error) {
			close(waitCalled)
			return -1, false, errors.New("injected kevent EACCES")
		},
	}
	exec2.SwitchSession(outID)
	defer exec2.CloseJobs(context.Background())

	recovered, err := exec2.RecoverSessionJobs(outID, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(recovered) != 1 || recovered[0].Status != JobRunning {
		t.Fatalf("recovered = %+v, want running", recovered)
	}
	<-waitCalled

	job := exec2.registry().Get("bg-1")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if job.Snapshot().WaitError != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	snap := job.Snapshot()
	if snap.Status != JobRunning {
		t.Fatalf("job status after wait error = %q, want running (must never mark done)", snap.Status)
	}
	if !strings.Contains(snap.WaitError, "injected kevent EACCES") || !strings.Contains(snap.RecoveryNote, "injected kevent EACCES") {
		t.Fatalf("wait error not reported in snapshot: %+v", snap)
	}
	select {
	case <-job.Done():
		t.Fatal("job.Done() closed after wait error")
	default:
	}

	// Active output mark must remain while the job is still running.
	absOutDir, _ := filepath.Abs(outDir)
	exec2.outMu.Lock()
	budget := exec2.outputBudgets[absOutDir]
	exec2.outMu.Unlock()
	if budget == nil {
		t.Fatal("expected active output budget entry")
	}
	budget.mu.Lock()
	activeStillMarked := budget.active[filepath.Base(outFile)]
	budget.mu.Unlock()
	if !activeStillMarked {
		t.Fatal("active output mark was removed despite wait error")
	}

	// Process must still be alive, and StopJob must succeed and kill it cleanly.
	if _, _, stillAlive := ProcessIdentity(pid); !stillAlive {
		t.Fatalf("process %d exited unexpectedly", pid)
	}
	stopRes, stopErr := exec2.StopJob("bg-1")
	if stopErr != nil {
		t.Fatalf("StopJob after wait error failed: %v (%s)", stopErr, stopRes.Text)
	}
	select {
	case <-waitDone:
	case <-time.After(3 * time.Second):
		t.Fatal("process was not killed by StopJob after wait error")
	}
	if job.Status() != JobDone {
		t.Fatalf("job status after StopJob = %q, want done", job.Status())
	}
	budget.mu.Lock()
	activeAfterStop := budget.active[filepath.Base(outFile)]
	budget.mu.Unlock()
	if activeAfterStop {
		t.Fatal("active output mark was not cleared after StopJob")
	}
}

func TestCrashRecoveryAdoptedLeaderExitStopsBackgroundChild(t *testing.T) {
	runCrashRecoveryAdoptedLeaderExitStopsBackgroundChild(t)
}

func runCrashRecoveryAdoptedLeaderExitStopsBackgroundChild(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-child-cleanup"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	childPIDFile := filepath.Join(root, "child.pid")
	releaseFile := filepath.Join(root, "release")

	helperCmd, meta := spawnCrashHelper(t, map[string]string{
		"GMH_HELPER_ROOT":      root,
		"GMH_HELPER_OUTDIR":    outDir,
		"GMH_HELPER_JOBSDIR":   jobsDir,
		"GMH_HELPER_OUTID":     outID,
		"GMH_HELPER_WAIT_TEXT": "CHILD-READY",
		"GMH_HELPER_CMD": fmt.Sprintf(
			"sleep 30 & echo $! > %q; printf 'CHILD-READY\\n'; while [ ! -f %q ]; do sleep 0.05; done; exit 0",
			childPIDFile, releaseFile,
		),
	})
	if err := helperCmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helperCmd.Wait()

	pidBytes, err := os.ReadFile(childPIDFile)
	if err != nil {
		t.Fatal(err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil || childPID <= 0 {
		t.Fatalf("invalid child pid %q: %v", string(pidBytes), err)
	}
	t.Cleanup(func() {
		if p, err := os.FindProcess(childPID); err == nil {
			_ = p.Kill()
		}
	})
	if _, _, childAlive := ProcessIdentity(childPID); !childAlive {
		t.Fatalf("child pid %d not alive before adoption", childPID)
	}

	exec2 := &Executor{Root: root, OutputDir: outDir, OutputID: outID, JobsDir: jobsDir}
	exec2.SwitchSession(outID)
	defer exec2.CloseJobs(context.Background())

	recovered, err := exec2.RecoverSessionJobs(outID, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(recovered) != 1 || recovered[0].Status != JobRunning {
		t.Fatalf("recovered = %+v, want 1 running", recovered)
	}

	// Let the adopted leader exit cleanly.
	if err := os.WriteFile(releaseFile, []byte("go\n"), 0644); err != nil {
		t.Fatal(err)
	}
	job := exec2.registry().Get(meta.JobID)
	select {
	case <-job.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("adopted job did not finish after leader exit")
	}

	// The background child spawned by the adopted leader must be stopped.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, _, childAlive := ProcessIdentity(childPID); !childAlive {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("background child pid %d stayed alive after adopted leader %d exited", childPID, meta.PID)
}

func TestStopAdoptedProcessGroupAfterExitRefusesUnverifiedReusedGroup(t *testing.T) {
	root := t.TempDir()
	childPIDFile := filepath.Join(root, "child.pid")
	cmd := exec.CommandContext(t.Context(), "bash", "-c", fmt.Sprintf("sleep 30 & echo $! > %q", childPIDFile))
	configureProcess(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	leaderPID := cmd.Process.Pid
	_ = cmd.Wait()

	pidBytes, err := os.ReadFile(childPIDFile)
	if err != nil {
		t.Fatal(err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil || childPID <= 0 {
		t.Fatalf("invalid child pid %q: %v", string(pidBytes), err)
	}
	t.Cleanup(func() {
		if p, err := os.FindProcess(childPID); err == nil {
			_ = p.Kill()
		}
	})

	info := inspectProcess(childPID)
	if !info.Alive || info.PGID <= 0 {
		t.Fatalf("child pid %d not inspectable: %+v", childPID, info)
	}

	// Case 1: ExitObservedAt is zero and no surviving member is directly tied by
	// PID or PPID to the original leader (simulating a stale PGID after reuse).
	unverifiedProof := processGroupProof{
		Leader: ProcessIdentityInfo{
			PID:        leaderPID + 999999,
			PGID:       info.PGID,
			StartToken: info.StartToken,
		},
		UID:    info.UID,
		HasUID: info.HasUID,
		SID:    info.SID,
		Sess:   info.Sess,
	}
	if err := stopAdoptedProcessGroupAfterExit(unverifiedProof); !errors.Is(err, ErrProcessIdentityMismatch) {
		t.Fatalf("unverified post-exit proof err = %v, want ErrProcessIdentityMismatch", err)
	}
	if !inspectProcess(childPID).Alive {
		t.Fatalf("child pid %d was killed despite unverified proof", childPID)
	}

	// Case 2: ExitObservedAt is set with a valid platform start token, and a
	// member predates the leader's start time.
	var futureTok, olderTok string
	switch runtime.GOOS {
	case "darwin":
		futureTok = fmt.Sprintf("%d:0", time.Now().Add(time.Hour).Unix())
		olderTok = fmt.Sprintf("%d:0", time.Now().Add(-time.Hour).Unix())
	case "linux":
		olderTok = "1"
		futureTok = "999999999999"
		if data, rerr := os.ReadFile("/proc/sys/kernel/random/boot_id"); rerr == nil {
			if boot := strings.TrimSpace(string(data)); boot != "" {
				olderTok = boot + ":1"
				futureTok = boot + ":999999999999"
			}
		}
	default:
		futureTok = info.StartToken
		olderTok = info.StartToken
	}
	predatedProof := processGroupProof{
		Leader: ProcessIdentityInfo{
			PID:        leaderPID,
			PGID:       info.PGID,
			StartToken: futureTok,
		},
		UID:            info.UID,
		HasUID:         info.HasUID,
		SID:            info.SID,
		Sess:           info.Sess,
		ExitObservedAt: time.Now(),
	}
	if err := stopAdoptedProcessGroupAfterExit(predatedProof); !errors.Is(err, ErrProcessIdentityMismatch) {
		t.Fatalf("predated member proof err = %v, want ErrProcessIdentityMismatch", err)
	}
	if !inspectProcess(childPID).Alive {
		t.Fatalf("child pid %d was killed despite predating leader start token", childPID)
	}

	// Case 3: Valid older leader start token + nonzero ExitObservedAt, but the
	// surviving group/members have no verified tie to the adopted job (simulates
	// a same-user/same-session replacement PGID started before cleanup ran).
	reusedProof := processGroupProof{
		Leader: ProcessIdentityInfo{
			PID:        leaderPID + 999999,
			PGID:       info.PGID,
			StartToken: olderTok,
		},
		UID:            info.UID,
		HasUID:         info.HasUID,
		SID:            info.SID,
		Sess:           info.Sess,
		ExitObservedAt: time.Now(),
	}
	if err := stopAdoptedProcessGroupAfterExit(reusedProof); !errors.Is(err, ErrProcessIdentityMismatch) {
		t.Fatalf("valid older leader + nonzero cutoff without verified members err = %v, want ErrProcessIdentityMismatch", err)
	}
	if !inspectProcess(childPID).Alive {
		t.Fatalf("child pid %d was killed despite lacking verified membership", childPID)
	}

	// Case 4: Once-verified stale proof from an exited group (VerifiedAt set and
	// KnownMembers containing the old leader) must still refuse an unrelated
	// replacement sharing UID/session without dedicated session ownership.
	sharedCmd := exec.CommandContext(t.Context(), "bash", "-c", fmt.Sprintf("sleep 30 & echo $! > %q", filepath.Join(root, "shared.pid")))
	configureSharedSessionProcess(sharedCmd)
	if err := sharedCmd.Start(); err != nil {
		t.Fatal(err)
	}
	sharedLeaderPID := sharedCmd.Process.Pid
	_ = sharedCmd.Wait()
	sharedBytes, err := os.ReadFile(filepath.Join(root, "shared.pid"))
	if err != nil {
		t.Fatal(err)
	}
	sharedChildPID, err := strconv.Atoi(strings.TrimSpace(string(sharedBytes)))
	if err != nil || sharedChildPID <= 0 {
		t.Fatalf("invalid shared child pid %q: %v", string(sharedBytes), err)
	}
	t.Cleanup(func() {
		if p, err := os.FindProcess(sharedChildPID); err == nil {
			_ = p.Kill()
		}
	})
	sharedInfo := inspectProcess(sharedChildPID)
	if !sharedInfo.Alive || sharedInfo.PGID <= 0 {
		t.Fatalf("shared child not inspectable: %+v", sharedInfo)
	}
	staleOnceVerifiedShared := processGroupProof{
		Leader: ProcessIdentityInfo{
			PID:        sharedLeaderPID,
			PGID:       sharedInfo.PGID,
			StartToken: olderTok,
		},
		UID:          sharedInfo.UID,
		HasUID:       sharedInfo.HasUID,
		SID:          sharedInfo.SID,
		Sess:         sharedInfo.Sess,
		KnownMembers: map[int]string{sharedLeaderPID: olderTok},
		VerifiedAt:   time.Now().Add(-time.Minute),
	}
	if err := stopAdoptedProcessGroupAfterExit(staleOnceVerifiedShared); !errors.Is(err, ErrProcessIdentityMismatch) {
		t.Fatalf("once-verified stale shared-session proof err = %v, want ErrProcessIdentityMismatch", err)
	}
	if !inspectProcess(sharedChildPID).Alive {
		t.Fatalf("shared-session child pid %d was killed by stale proof", sharedChildPID)
	}

	// Also verify a once-verified proof captured from a real Setsid leader refuses
	// an unrelated Setsid replacement group even if its PGID is tested directly.
	oldCmd := exec.CommandContext(t.Context(), "bash", "-c", "sleep 30")
	configureProcess(oldCmd)
	if err := oldCmd.Start(); err != nil {
		t.Fatal(err)
	}
	oldPID := oldCmd.Process.Pid
	oldInfo := inspectProcess(oldPID)
	oldProof := processGroupProof{
		Leader: ProcessIdentityInfo{PID: oldPID, PGID: oldInfo.PGID, StartToken: oldInfo.StartToken},
		UID:    oldInfo.UID,
		HasUID: oldInfo.HasUID,
		SID:    oldInfo.SID,
		Sess:   oldInfo.Sess,
	}
	captureVerifiedGroupProof(&oldProof)
	defer closeVerifiedGroupProof(&oldProof)
	_ = oldCmd.Process.Kill()
	_ = oldCmd.Wait()
	staleCrossSession := oldProof
	staleCrossSession.Leader.PGID = info.PGID
	if err := stopAdoptedProcessGroupAfterExit(staleCrossSession); !errors.Is(err, ErrProcessIdentityMismatch) {
		t.Fatalf("once-verified stale Setsid proof against unrelated group err = %v, want ErrProcessIdentityMismatch", err)
	}
	if !inspectProcess(childPID).Alive {
		t.Fatalf("child pid %d was killed by once-verified stale Setsid proof", childPID)
	}
}

func TestCrashRecoveryPostExitCleanupFailureRetryFinalizesJob(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-cleanup-retry"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	if err := os.MkdirAll(outDir, 0700); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), "bash", "-c", "sleep 30")
	configureProcess(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	t.Cleanup(func() { _ = killProcessTree(cmd) })

	pid := cmd.Process.Pid
	pgid := processGroupID(pid)
	_, startToken, alive := ProcessIdentity(pid)
	if !alive {
		t.Fatalf("process %d not alive", pid)
	}
	if err := savePersistedJob(jobsDir, PersistedJob{
		ID:             "bg-1",
		Started:        time.Now().Add(-time.Second),
		Deadline:       time.Now().Add(time.Minute),
		Command:        "sleep 30",
		Cwd:            root,
		OutputID:       outID,
		PID:            pid,
		PGID:           pgid,
		ProcessStarted: startToken,
		Status:         JobRunning,
	}); err != nil {
		t.Fatal(err)
	}

	failCleanup := true
	var cleanupMu sync.Mutex
	exec2 := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		stopAdoptedGroupAfterExit: func(proof processGroupProof) error {
			cleanupMu.Lock()
			fail := failCleanup
			cleanupMu.Unlock()
			if fail {
				return fmt.Errorf("injected transient EMFILE")
			}
			return stopAdoptedProcessGroupAfterExit(proof)
		},
	}
	exec2.SwitchSession(outID)
	defer exec2.CloseJobs(context.Background())

	recJobs, err := loadPersistedJobs(jobsDir)
	if err != nil || len(recJobs) != 1 {
		t.Fatalf("loadPersistedJobs = %+v, err=%v", recJobs, err)
	}
	info := inspectProcess(pid)
	proof := processGroupProof{
		Leader: ProcessIdentityInfo{PID: pid, PGID: pgid, StartToken: startToken},
		UID:    info.UID,
		HasUID: info.HasUID,
		SID:    info.SID,
		Sess:   info.Sess,
	}
	captureVerifiedGroupProof(&proof)
	job := exec2.newRecoveredJobObject(recJobs[0], jobsDir, JobRunning, false, false, "adopted", JobResult{})
	job.groupProof = proof
	exec2.registry().addPreserved(job)

	// Exercise the REAL cleanup path: call cleanupAdoptedGroupAfterExit directly
	// (as monitorAdoptedJob does on post-exit). It must record StopError, set
	// monitorFailed = true under proofFDMu, and return true.
	if !job.cleanupAdoptedGroupAfterExit(false) {
		t.Fatal("cleanupAdoptedGroupAfterExit returned false on failure, want true")
	}
	if job.Status() != JobRunning {
		t.Fatalf("status after transient cleanup error = %q, want running", job.Status())
	}
	if job.Snapshot().WaitError == "" {
		t.Fatal("WaitError was not recorded on transient cleanup error")
	}

	// Resolve the transient failure.
	cleanupMu.Lock()
	failCleanup = false
	cleanupMu.Unlock()

	// Retry via CancelErr: serialized against cleanupAdoptedGroupAfterExit,
	// must succeed AND finalize the job to JobDone.
	if err := job.CancelErr(); err != nil {
		t.Fatalf("retry CancelErr failed: %v", err)
	}
	select {
	case <-job.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("job.Done() remained open after successful CancelErr retry")
	}
	if job.Status() != JobDone {
		t.Fatalf("job status after CancelErr retry = %q, want done", job.Status())
	}
	select {
	case <-waitDone:
	case <-time.After(3 * time.Second):
		t.Fatal("process was not stopped by CancelErr retry")
	}
}

func TestCrashRecoveryWaitErrorFollowedByNormalLeaderExitStillStopsChild(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-wait-err-reparent"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	childPIDFile := filepath.Join(root, "child.pid")
	releaseFile := filepath.Join(root, "release")

	helperCmd, meta := spawnCrashHelper(t, map[string]string{
		"GMH_HELPER_ROOT":      root,
		"GMH_HELPER_OUTDIR":    outDir,
		"GMH_HELPER_JOBSDIR":   jobsDir,
		"GMH_HELPER_OUTID":     outID,
		"GMH_HELPER_WAIT_TEXT": "CHILD-READY",
		"GMH_HELPER_CMD": fmt.Sprintf(
			"sleep 30 & echo $! > %q; printf 'CHILD-READY\\n'; while [ ! -f %q ]; do sleep 0.05; done; exit 0",
			childPIDFile, releaseFile,
		),
	})
	if err := helperCmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helperCmd.Wait()

	pidBytes, err := os.ReadFile(childPIDFile)
	if err != nil {
		t.Fatal(err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil || childPID <= 0 {
		t.Fatalf("invalid child pid %q: %v", string(pidBytes), err)
	}
	t.Cleanup(func() {
		if p, err := os.FindProcess(childPID); err == nil {
			_ = p.Kill()
		}
	})

	waitCalled := make(chan struct{})
	exec2 := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		waitAdopted: func(ctx context.Context, id ProcessIdentityInfo) (int, bool, error) {
			close(waitCalled)
			return -1, false, errors.New("injected kevent EACCES")
		},
	}
	exec2.SwitchSession(outID)
	defer exec2.CloseJobs(context.Background())

	recovered, err := exec2.RecoverSessionJobs(outID, nil, nil, nil)
	if err != nil || len(recovered) != 1 || recovered[0].Status != JobRunning {
		t.Fatalf("recovered = %+v, err=%v", recovered, err)
	}
	<-waitCalled

	job := exec2.registry().Get(meta.JobID)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if job.Snapshot().WaitError != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if job.Snapshot().WaitError == "" || job.Status() != JobRunning {
		t.Fatalf("expected WaitError and JobRunning, got %+v", job.Snapshot())
	}

	// Now let the adopted shell exit normally so the child is reparented to PID 1.
	if err := os.WriteFile(releaseFile, []byte("go\n"), 0644); err != nil {
		t.Fatal(err)
	}
	leaderDeadBy := time.Now().Add(3 * time.Second)
	for time.Now().Before(leaderDeadBy) {
		if _, _, leaderAlive := ProcessIdentity(meta.PID); !leaderAlive {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, _, leaderAlive := ProcessIdentity(meta.PID); leaderAlive {
		t.Fatalf("leader PID %d did not exit after release", meta.PID)
	}

	// Automatic fallback observation on normal leader exit must clean up the child
	// process group and finalize the job without requiring manual StopJob.
	select {
	case <-job.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("adopted job did not finish after leader exited normally")
	}
	if job.Status() != JobDone {
		t.Fatalf("job status after normal leader exit = %q, want done", job.Status())
	}
	snap := job.Snapshot()
	if !strings.Contains(snap.WaitError, "injected kevent EACCES") {
		t.Fatalf("wait error was lost after normal leader exit cleanup: %+v", snap)
	}
	childDeadBy := time.Now().Add(3 * time.Second)
	for time.Now().Before(childDeadBy) {
		if _, _, childAlive := ProcessIdentity(childPID); !childAlive {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("reparented child PID %d survived normal leader exit cleanup", childPID)
}

func TestCrashRecoveryChildForkedAfterWaitErrorStillStopsOnLeaderExit(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-fork-after-wait-err"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	childPIDFile := filepath.Join(root, "child.pid")
	triggerFile := filepath.Join(root, "fork-and-exit")

	helperCmd, meta := spawnCrashHelper(t, map[string]string{
		"GMH_HELPER_ROOT":      root,
		"GMH_HELPER_OUTDIR":    outDir,
		"GMH_HELPER_JOBSDIR":   jobsDir,
		"GMH_HELPER_OUTID":     outID,
		"GMH_HELPER_WAIT_TEXT": "NO-CHILD-YET",
		"GMH_HELPER_CMD": fmt.Sprintf(
			"printf 'NO-CHILD-YET\\n'; while [ ! -f %q ]; do sleep 0.05; done; (exec 3>&-; sleep 30) & echo $! > %q; exit 0",
			triggerFile, childPIDFile,
		),
	})
	if err := helperCmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helperCmd.Wait()

	waitCalled := make(chan struct{})
	exec2 := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		waitAdopted: func(ctx context.Context, id ProcessIdentityInfo) (int, bool, error) {
			close(waitCalled)
			return -1, false, errors.New("injected kevent EACCES")
		},
	}
	exec2.SwitchSession(outID)
	defer exec2.CloseJobs(context.Background())

	recovered, err := exec2.RecoverSessionJobs(outID, nil, nil, nil)
	if err != nil || len(recovered) != 1 || recovered[0].Status != JobRunning {
		t.Fatalf("recovered = %+v, err=%v", recovered, err)
	}
	<-waitCalled

	job := exec2.registry().Get(meta.JobID)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if job.Snapshot().WaitError != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if job.Snapshot().WaitError == "" || job.Status() != JobRunning {
		t.Fatalf("expected WaitError and JobRunning, got %+v", job.Snapshot())
	}

	// Fork a child AFTER the wait error and let the adopted shell exit immediately.
	if err := os.WriteFile(triggerFile, []byte("go\n"), 0644); err != nil {
		t.Fatal(err)
	}
	var childPID int
	childPoll := time.Now().Add(3 * time.Second)
	for time.Now().Before(childPoll) {
		if b, rerr := os.ReadFile(childPIDFile); rerr == nil {
			if p, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && p > 0 {
				childPID = p
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if childPID <= 0 {
		t.Fatal("child PID file was not written after trigger")
	}
	t.Cleanup(func() {
		if p, err := os.FindProcess(childPID); err == nil {
			_ = p.Kill()
		}
	})

	leaderDeadBy := time.Now().Add(3 * time.Second)
	for time.Now().Before(leaderDeadBy) {
		if _, _, leaderAlive := ProcessIdentity(meta.PID); !leaderAlive {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, _, leaderAlive := ProcessIdentity(meta.PID); leaderAlive {
		t.Fatalf("leader PID %d did not exit", meta.PID)
	}

	// Automatic fallback observation on normal leader exit must clean up the child
	// forked after wait error and finalize the job without requiring manual StopJob.
	select {
	case <-job.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("adopted job did not finish after leader exit")
	}
	if job.Status() != JobDone {
		t.Fatalf("job status after normal leader exit = %q, want done", job.Status())
	}
	childDeadBy := time.Now().Add(3 * time.Second)
	for time.Now().Before(childDeadBy) {
		if _, _, childAlive := ProcessIdentity(childPID); !childAlive {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("child PID %d forked after wait error survived normal leader exit cleanup", childPID)
}

func TestCrashRecoveryChildForkedAfterAdoptionStillStopsOnNormalExit(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-fork-after-adopt"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	childPIDFile := filepath.Join(root, "child.pid")
	triggerFile := filepath.Join(root, "fork-and-exit")

	helperCmd, meta := spawnCrashHelper(t, map[string]string{
		"GMH_HELPER_ROOT":      root,
		"GMH_HELPER_OUTDIR":    outDir,
		"GMH_HELPER_JOBSDIR":   jobsDir,
		"GMH_HELPER_OUTID":     outID,
		"GMH_HELPER_WAIT_TEXT": "NO-CHILD-YET",
		"GMH_HELPER_CMD": fmt.Sprintf(
			"printf 'NO-CHILD-YET\\n'; while [ ! -f %q ]; do sleep 0.05; done; (exec 3>&-; sleep 30) & echo $! > %q; exit 0",
			triggerFile, childPIDFile,
		),
	})
	if err := helperCmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helperCmd.Wait()

	exec2 := &Executor{Root: root, OutputDir: outDir, OutputID: outID, JobsDir: jobsDir}
	exec2.SwitchSession(outID)
	defer exec2.CloseJobs(context.Background())

	recovered, err := exec2.RecoverSessionJobs(outID, nil, nil, nil)
	if err != nil || len(recovered) != 1 || recovered[0].Status != JobRunning {
		t.Fatalf("recovered = %+v, err=%v", recovered, err)
	}

	// Fork a child AFTER adoption/normal waiter start and let the shell exit immediately.
	if err := os.WriteFile(triggerFile, []byte("go\n"), 0644); err != nil {
		t.Fatal(err)
	}
	var childPID int
	childPoll := time.Now().Add(3 * time.Second)
	for time.Now().Before(childPoll) {
		if b, rerr := os.ReadFile(childPIDFile); rerr == nil {
			if p, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && p > 0 {
				childPID = p
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if childPID <= 0 {
		t.Fatal("child PID file was not written after trigger")
	}
	t.Cleanup(func() {
		if p, err := os.FindProcess(childPID); err == nil {
			_ = p.Kill()
		}
	})

	job := exec2.registry().Get(meta.JobID)
	select {
	case <-job.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("adopted job did not finish after leader exit")
	}
	if job.Status() != JobDone {
		t.Fatalf("job status after normal leader exit = %q, want done", job.Status())
	}
	childDeadBy := time.Now().Add(3 * time.Second)
	for time.Now().Before(childDeadBy) {
		if _, _, childAlive := ProcessIdentity(childPID); !childAlive {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("child PID %d forked after adoption survived normal leader exit", childPID)
}

func TestCrashRecoveryCloseJobsStopFailureRemainsRunningAndRetryable(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-close-stop-fail"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	if err := os.MkdirAll(outDir, 0700); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), "bash", "-c", "sleep 30")
	configureProcess(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	t.Cleanup(func() { _ = killProcessTree(cmd) })

	pid := cmd.Process.Pid
	pgid := processGroupID(pid)
	_, startToken, alive := ProcessIdentity(pid)
	if !alive {
		t.Fatalf("process %d not alive", pid)
	}
	if err := savePersistedJob(jobsDir, PersistedJob{
		ID:             "bg-1",
		Started:        time.Now().Add(-time.Second),
		Deadline:       time.Now().Add(time.Minute),
		Command:        "sleep 30",
		Cwd:            root,
		OutputID:       outID,
		PID:            pid,
		PGID:           pgid,
		ProcessStarted: startToken,
		Status:         JobRunning,
	}); err != nil {
		t.Fatal(err)
	}

	waitReady := make(chan struct{})
	exec2 := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		waitAdopted: func(ctx context.Context, id ProcessIdentityInfo) (int, bool, error) {
			close(waitReady)
			<-ctx.Done()
			return -1, false, context.Cause(ctx)
		},
	}
	exec2.SwitchSession(outID)
	recovered, err := exec2.RecoverSessionJobs(outID, nil, nil, nil)
	if err != nil || len(recovered) != 1 {
		t.Fatalf("RecoverSessionJobs = %+v, err=%v", recovered, err)
	}
	<-waitReady

	job := exec2.registry().Get("bg-1")
	origCloseStop := job.closeStop
	injectedErr := errors.New("injected stop EPERM")
	failFirst := true
	job.mu.Lock()
	job.closeStop = func() error {
		if failFirst {
			failFirst = false
			job.recordStopError(injectedErr)
			return injectedErr
		}
		return origCloseStop()
	}
	job.mu.Unlock()

	closeCtx, cancelClose := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelClose()
	if err := exec2.CloseJobs(closeCtx); !errors.Is(err, injectedErr) {
		t.Fatalf("CloseJobs err = %v, want injectedErr (and must not return nil or hang)", err)
	}
	if job.Status() != JobRunning {
		t.Fatalf("job status after failed shutdown stop = %q, want running", job.Status())
	}
	if !strings.Contains(job.Snapshot().WaitError, "injected stop EPERM") {
		t.Fatalf("WaitError = %q, want injected stop EPERM", job.Snapshot().WaitError)
	}
	select {
	case <-job.Done():
		t.Fatal("job.Done() must remain open when shutdown stop failed")
	default:
	}

	// Retry CloseJobs after transient failure clears: must now stop the process cleanly.
	retryCtx, cancelRetry := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelRetry()
	if err := exec2.CloseJobs(retryCtx); err != nil {
		t.Fatalf("retry CloseJobs failed: %v", err)
	}
	if job.Status() != JobDone {
		t.Fatalf("job status after retry CloseJobs = %q, want done", job.Status())
	}
	select {
	case <-waitDone:
	case <-time.After(3 * time.Second):
		t.Fatal("process was not stopped on CloseJobs retry")
	}
}

func TestCrashRecoveryWaitErrorAudit(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-wait-err-audit"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	releaseFile := filepath.Join(root, "release")

	helperCmd, meta := spawnCrashHelper(t, map[string]string{
		"GMH_HELPER_ROOT":      root,
		"GMH_HELPER_OUTDIR":    outDir,
		"GMH_HELPER_JOBSDIR":   jobsDir,
		"GMH_HELPER_OUTID":     outID,
		"GMH_HELPER_WAIT_TEXT": "READY",
		"GMH_HELPER_CMD": fmt.Sprintf(
			"printf 'READY\\n'; while [ ! -f %q ]; do sleep 0.05; done; exit 17",
			releaseFile,
		),
	})
	if err := helperCmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helperCmd.Wait()

	var auditMu sync.Mutex
	var auditEntries []AuditEntry
	auditFn := func(e AuditEntry) {
		auditMu.Lock()
		auditEntries = append(auditEntries, e)
		auditMu.Unlock()
	}

	waitCalled := make(chan struct{})
	exec2 := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		Audit:     auditFn,
		waitAdopted: func(ctx context.Context, id ProcessIdentityInfo) (int, bool, error) {
			close(waitCalled)
			return -1, false, errors.New("injected kevent EACCES")
		},
	}
	exec2.SwitchSession(outID)
	defer exec2.CloseJobs(context.Background())

	recovered, err := exec2.RecoverSessionJobs(outID, nil, nil, nil)
	if err != nil || len(recovered) != 1 || recovered[0].Status != JobRunning {
		t.Fatalf("recovered = %+v, err=%v", recovered, err)
	}
	<-waitCalled

	job := exec2.registry().Get(meta.JobID)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if job.Snapshot().WaitError != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if job.Snapshot().WaitError == "" {
		t.Fatal("expected WaitError before release")
	}

	if err := os.WriteFile(releaseFile, []byte("go\n"), 0644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-job.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("adopted job did not finish after non-zero exit under fallback polling")
	}

	res, ok := job.Result()
	if !ok {
		t.Fatal("expected job result")
	}
	wantCode, wantErr := -1, errAdoptedProcessExited
	if runtime.GOOS == "linux" {
		wantCode, wantErr = 17, recordedBashExitError(17)
	}
	if res.ExitCode != wantCode || res.ExitCodeUnknown != (wantCode == -1) || res.Err == nil || res.Err.Error() != wantErr.Error() {
		t.Fatalf("Result = %+v, want exit %d and error %q", res, wantCode, wantErr)
	}

	auditMu.Lock()
	defer auditMu.Unlock()
	if len(auditEntries) != 1 {
		t.Fatalf("audit entries = %+v, want 1 entry", auditEntries)
	}
	if auditEntries[0].ExitCode != wantCode || auditEntries[0].Error != wantErr.Error() {
		t.Fatalf("audit entry = %+v, want exit %d and error %q", auditEntries[0], wantCode, wantErr)
	}
}

func TestCrashRecoveryTokenlessLegacyChildForkedAfterAdoptionStillStopsOnNormalExit(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-legacy-tokenless-late-fork"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	if err := os.MkdirAll(outDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(jobsDir, 0700); err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(outDir, "bash-legacy.log")
	logF, err := os.OpenFile(outFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		t.Fatal(err)
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		_ = logF.Close()
		t.Fatal(err)
	}

	triggerFile := filepath.Join(root, "fork-and-exit")
	readyFile := filepath.Join(root, "ready")
	childPIDFile := filepath.Join(root, "child.pid")
	cmd := exec.CommandContext(t.Context(), "bash", "-c", fmt.Sprintf(
		"touch %q; while [ ! -f %q ]; do sleep 0.05; done; (exec 3>&-; exec sleep 30) & echo $! > %q; exit 0",
		readyFile, triggerFile, childPIDFile,
	))
	configureProcess(cmd)
	cmd.Stdout = writer
	cmd.Stderr = writer
	// Ensure no GMH_JOB_TOKEN is present in the environment, matching a pre-upgrade job.
	var cleanEnv []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, jobTokenEnvVar+"=") {
			cleanEnv = append(cleanEnv, kv)
		}
	}
	cmd.Env = cleanEnv
	if err := cmd.Start(); err != nil {
		_ = reader.Close()
		_ = writer.Close()
		_ = logF.Close()
		t.Fatal(err)
	}
	_ = writer.Close()
	pipeDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(logF, reader)
		close(pipeDone)
	}()
	leaderPID := cmd.Process.Pid
	waitLeaderDone := make(chan error, 1)
	go func() { waitLeaderDone <- cmd.Wait() }()
	t.Cleanup(func() { _ = killProcessTree(cmd) })

	readyBy := time.Now().Add(3 * time.Second)
	for time.Now().Before(readyBy) {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	// Simulate harness crash before recovery: close reader end and log file while child keeps pipe write FD.
	_ = reader.Close()
	_ = logF.Close()
	<-pipeDone

	pgid, startTok, alive := ProcessIdentity(leaderPID)
	if !alive {
		t.Fatalf("legacy leader PID %d not alive", leaderPID)
	}

	// Write a legacy persisted job JSON with empty JobToken.
	rec := PersistedJob{
		ID:             "bg-legacy",
		Started:        time.Now().Add(-time.Second),
		Unlimited:      true,
		Command:        "legacy tokenless job",
		Cwd:            root,
		OutputFile:     outFile,
		OutputID:       outID,
		PID:            leaderPID,
		PGID:           pgid,
		ProcessStarted: startTok,
		JobToken:       "",
		Status:         JobRunning,
	}
	if err := savePersistedJob(jobsDir, rec); err != nil {
		t.Fatal(err)
	}

	exec2 := &Executor{Root: root, OutputDir: outDir, OutputID: outID, JobsDir: jobsDir}
	exec2.SwitchSession(outID)
	defer exec2.CloseJobs(context.Background())

	recovered, err := exec2.RecoverSessionJobs(outID, nil, nil, nil)
	if err != nil || len(recovered) != 1 || recovered[0].Status != JobRunning {
		t.Fatalf("recovered = %+v, err=%v", recovered, err)
	}
	job := exec2.registry().Get("bg-legacy")
	if job == nil || job.JobToken != "" {
		t.Fatalf("expected tokenless adopted job, got %+v", job)
	}

	if err := os.WriteFile(triggerFile, []byte("go\n"), 0644); err != nil {
		t.Fatal(err)
	}
	<-waitLeaderDone

	var childPID int
	childPoll := time.Now().Add(3 * time.Second)
	for time.Now().Before(childPoll) {
		if b, rerr := os.ReadFile(childPIDFile); rerr == nil {
			if p, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && p > 0 {
				childPID = p
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if childPID <= 0 {
		t.Fatal("child PID file was not written")
	}
	t.Cleanup(func() {
		if p, err := os.FindProcess(childPID); err == nil {
			_ = p.Kill()
		}
	})

	select {
	case <-job.Done():
	case <-time.After(5 * time.Second):
		t.Fatalf("tokenless legacy job did not finish after leader exit (status=%q waitErr=%q)", job.Status(), job.Snapshot().WaitError)
	}
	if job.Status() != JobDone {
		t.Fatalf("tokenless legacy job status = %q, want done (recoveryNote=%q waitErr=%q)", job.Status(), job.Snapshot().RecoveryNote, job.Snapshot().WaitError)
	}
	childDeadBy := time.Now().Add(3 * time.Second)
	for time.Now().Before(childDeadBy) {
		if _, _, childAlive := ProcessIdentity(childPID); !childAlive {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("child PID %d forked from tokenless legacy job survived leader exit", childPID)
}

func TestCrashRecoveryIncompleteProofKeepsJobStoppable(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-incomplete-retry"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	releaseFile := filepath.Join(root, "release")

	helperCmd, meta := spawnCrashHelper(t, map[string]string{
		"GMH_HELPER_ROOT":      root,
		"GMH_HELPER_OUTDIR":    outDir,
		"GMH_HELPER_JOBSDIR":   jobsDir,
		"GMH_HELPER_OUTID":     outID,
		"GMH_HELPER_WAIT_TEXT": "READY",
		"GMH_HELPER_CMD":       fmt.Sprintf("printf 'READY\\n'; while [ ! -f %q ]; do sleep 0.05; done; exit 0", releaseFile),
	})
	if err := helperCmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helperCmd.Wait()

	var attemptsMu sync.Mutex
	attempts := 0
	exec2 := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		stopAdoptedGroupAfterExit: func(proof processGroupProof) error {
			attemptsMu.Lock()
			attempts++
			n := attempts
			attemptsMu.Unlock()
			if n <= 2 {
				return fmt.Errorf("incomplete verification proof for tokenless pgid %d: %w", proof.Leader.PGID, errIncompleteGroupProof)
			}
			return os.ErrProcessDone
		},
	}
	exec2.SwitchSession(outID)
	defer exec2.CloseJobs(context.Background())

	recovered, err := exec2.RecoverSessionJobs(outID, nil, nil, nil)
	if err != nil || len(recovered) != 1 || recovered[0].Status != JobRunning {
		t.Fatalf("recovered = %+v, err=%v", recovered, err)
	}
	job := exec2.registry().Get(meta.JobID)

	if err := os.WriteFile(releaseFile, []byte("go\n"), 0644); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		snap := job.Snapshot()
		if snap.WaitError != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	snap := job.Snapshot()
	if snap.Status != JobRunning {
		t.Fatalf("status after incomplete-proof cleanup = %q, want running (must not mark unknown)", snap.Status)
	}
	if !strings.Contains(snap.WaitError, "incomplete") {
		t.Fatalf("WaitError = %q, want incomplete-proof message", snap.WaitError)
	}

	// First manual StopJob still receives incomplete proof: must stay running/retryable (not unknown).
	if _, firstStopErr := exec2.StopJob(meta.JobID); !errors.Is(firstStopErr, errIncompleteGroupProof) {
		t.Fatalf("first StopJob err = %v, want errIncompleteGroupProof", firstStopErr)
	}
	if job.Status() != JobRunning {
		t.Fatalf("status after failed StopJob retry = %q, want running (must not mark unknown)", job.Status())
	}

	// Second StopJob once group clears must succeed and finalize cleanly.
	res, stopErr := exec2.StopJob(meta.JobID)
	if stopErr != nil {
		t.Fatalf("retry StopJob after incomplete proof failed: %v (%s)", stopErr, res.Text)
	}
	if job.Status() != JobDone {
		t.Fatalf("status after retry StopJob = %q, want done", job.Status())
	}
}

func TestCrashRecoveryVerifiedChildForkedAfterCleanupErrorStillStops(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-grandchild-after-exit"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	c1Ready := filepath.Join(root, "c1.ready")
	c1Trigger := filepath.Join(root, "c1.fork")
	c1File := filepath.Join(root, "c1.pid")
	c2File := filepath.Join(root, "c2.pid")
	leaderRel := filepath.Join(root, "leader.rel")

	helperCmd, meta := spawnCrashHelper(t, map[string]string{
		"GMH_HELPER_ROOT":      root,
		"GMH_HELPER_OUTDIR":    outDir,
		"GMH_HELPER_JOBSDIR":   jobsDir,
		"GMH_HELPER_OUTID":     outID,
		"GMH_HELPER_WAIT_TEXT": "C1-READY",
		"GMH_HELPER_CMD": fmt.Sprintf(
			"((while [ ! -f %q ]; do sleep 0.02; done; (sleep 30 & echo $! > %q; wait) & echo $! > %q; wait) & echo $! > %q) & touch %q; printf 'C1-READY\\n'; while [ ! -f %q ]; do sleep 0.02; done; exit 0",
			c1Trigger, filepath.Join(root, "c3.pid"), c2File, c1File, c1Ready, leaderRel,
		),
	})
	if err := helperCmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helperCmd.Wait()

	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		if _, err := os.Stat(c1Ready); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	b1, err := os.ReadFile(c1File)
	if err != nil {
		t.Fatal(err)
	}
	c1PID, _ := strconv.Atoi(strings.TrimSpace(string(b1)))
	if c1PID <= 0 {
		t.Fatalf("invalid c1 pid %q", string(b1))
	}
	t.Cleanup(func() {
		if p, err := os.FindProcess(c1PID); err == nil {
			_ = p.Kill()
		}
	})

	var hookMu sync.Mutex
	failFirstCleanup := true
	cleanupSawFailure := make(chan struct{}, 1)
	exec2 := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		stopAdoptedGroupAfterExit: func(proof processGroupProof) error {
			hookMu.Lock()
			fail := failFirstCleanup
			if fail {
				failFirstCleanup = false
			}
			hookMu.Unlock()
			if fail {
				select {
				case cleanupSawFailure <- struct{}{}:
				default:
				}
				return errors.New("injected transient cleanup EMFILE")
			}
			return stopAdoptedProcessGroupAfterExit(proof)
		},
	}
	exec2.SwitchSession(outID)
	defer exec2.CloseJobs(context.Background())

	recovered, err := exec2.RecoverSessionJobs(outID, nil, nil, nil)
	if err != nil || len(recovered) != 1 || recovered[0].Status != JobRunning {
		t.Fatalf("recovered = %+v, err=%v", recovered, err)
	}
	job := exec2.registry().Get(meta.JobID)

	// Let leader exit while c1 is verified and recorded in KnownMembers.
	if err := os.WriteFile(leaderRel, []byte("go\n"), 0644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cleanupSawFailure:
	case <-time.After(4 * time.Second):
		t.Fatal("cleanup did not run after leader exit")
	}
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline) && job.Snapshot().WaitError == ""; {
		time.Sleep(15 * time.Millisecond)
	}

	// Wait past Darwin's 10ms ExitObservedAt tolerance, then have verified c1 fork c2 -> c3 (multi-hop).
	time.Sleep(30 * time.Millisecond)
	if err := os.WriteFile(c1Trigger, []byte("go\n"), 0644); err != nil {
		t.Fatal(err)
	}
	var c2PID, c3PID int
	c3File := filepath.Join(root, "c3.pid")
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		if b, err := os.ReadFile(c2File); err == nil {
			if p, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && p > 0 && p != c1PID {
				c2PID = p
			}
		}
		if b, err := os.ReadFile(c3File); err == nil {
			if p, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && p > 0 && p != c2PID {
				c3PID = p
			}
		}
		if c2PID > 0 && c3PID > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if c2PID <= 0 || c3PID <= 0 {
		t.Fatalf("grandchild chain c2 (%d) / c3 (%d) did not fork", c2PID, c3PID)
	}
	for _, p := range []int{c2PID, c3PID} {
		pidCopy := p
		t.Cleanup(func() {
			if proc, err := os.FindProcess(pidCopy); err == nil {
				_ = proc.Kill()
			}
		})
	}

	// Retry via StopJob must resolve c1 -> c2 -> c3 transitively (NOT reject on ExitObservedAt cutoff),
	// stop c1, c2, and c3, and finish JobDone.
	res, stopErr := exec2.StopJob(meta.JobID)
	if stopErr != nil {
		t.Fatalf("StopJob failed after verified descendant forked post-exit chain: %v (%s)", stopErr, res.Text)
	}
	if job.Status() != JobDone {
		t.Fatalf("job status = %q, want done", job.Status())
	}
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		if !inspectProcess(c1PID).Alive && !inspectProcess(c2PID).Alive && !inspectProcess(c3PID).Alive {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("c1 (%v), c2 (%v), or c3 (%v) survived StopJob cleanup",
		inspectProcess(c1PID).Alive, inspectProcess(c2PID).Alive, inspectProcess(c3PID).Alive)
}

func TestCrashRecoveryDeadlineRetriesTransientCleanupFailure(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-deadline-retry"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	childPIDFile := filepath.Join(root, "child.pid")

	helperCmd, meta := spawnCrashHelper(t, map[string]string{
		"GMH_HELPER_ROOT":      root,
		"GMH_HELPER_OUTDIR":    outDir,
		"GMH_HELPER_JOBSDIR":   jobsDir,
		"GMH_HELPER_OUTID":     outID,
		"GMH_HELPER_WAIT_TEXT": "CHILD-READY",
		"GMH_HELPER_CMD":       fmt.Sprintf("sleep 30 & echo $! > %q; printf 'CHILD-READY\\n'; sleep 30", childPIDFile),
	})
	if err := helperCmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helperCmd.Wait()

	b, err := os.ReadFile(childPIDFile)
	if err != nil {
		t.Fatal(err)
	}
	childPID, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	t.Cleanup(func() {
		if p, err := os.FindProcess(childPID); err == nil {
			_ = p.Kill()
		}
	})

	// Shorten deadline so it expires quickly after adoption.
	recs, err := loadPersistedJobs(jobsDir)
	if err != nil || len(recs) != 1 {
		t.Fatalf("loadPersistedJobs = %+v, err=%v", recs, err)
	}
	recs[0].Deadline = time.Now().Add(80 * time.Millisecond)
	recs[0].Unlimited = false
	if err := savePersistedJob(jobsDir, recs[0]); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	attempts := 0
	var attemptTimes []time.Time
	exec2 := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		waitAdopted: func(ctx context.Context, id ProcessIdentityInfo) (int, bool, error) {
			<-ctx.Done()
			return -1, false, ctx.Err()
		},
		stopAdoptedGroupAfterExit: func(proof processGroupProof) error {
			mu.Lock()
			attempts++
			n := attempts
			attemptTimes = append(attemptTimes, time.Now())
			mu.Unlock()
			if n <= 2 {
				return errors.New("injected transient cleanup EMFILE")
			}
			return stopAdoptedProcessGroupAfterExit(proof)
		},
	}
	exec2.SwitchSession(outID)
	defer exec2.CloseJobs(context.Background())

	if _, err := exec2.RecoverSessionJobs(outID, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	job := exec2.registry().Get(meta.JobID)
	select {
	case <-job.Done():
	case <-time.After(6 * time.Second):
		t.Fatalf("deadline job did not settle after transient cleanup retries (status=%q waitErr=%q)", job.Status(), job.Snapshot().WaitError)
	}
	res, ok := job.Result()
	if !ok || !IsTimeout(res.Err) {
		t.Fatalf("deadline Result = %+v, ok=%v, want timeoutError", res, ok)
	}
	mu.Lock()
	gotAttempts := attempts
	timesCopy := append([]time.Time(nil), attemptTimes...)
	mu.Unlock()
	if gotAttempts < 3 {
		t.Fatalf("expected >= 3 cleanup attempts via backoff retry, got %d", gotAttempts)
	}
	// Verify backoff (>=100ms) was respected even after waitAdopted returned on timeout cancellation.
	if len(timesCopy) >= 3 && timesCopy[2].Sub(timesCopy[0]) < 150*time.Millisecond {
		t.Fatalf("deadline retries busy-spun without backoff: attempt times = %v", timesCopy)
	}
	if inspectProcess(childPID).Alive {
		t.Fatalf("child pid %d survived deadline cleanup retry", childPID)
	}
}

func TestCrashRecoveryPendingCleanupSurvivesSecondRestart(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-two-restarts"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	childPIDFile := filepath.Join(root, "child.pid")
	relFile := filepath.Join(root, "leader.rel")

	helperCmd, meta := spawnCrashHelper(t, map[string]string{
		"GMH_HELPER_ROOT":      root,
		"GMH_HELPER_OUTDIR":    outDir,
		"GMH_HELPER_JOBSDIR":   jobsDir,
		"GMH_HELPER_OUTID":     outID,
		"GMH_HELPER_WAIT_TEXT": "CHILD-READY",
		"GMH_HELPER_CMD":       fmt.Sprintf("sleep 30 & echo $! > %q; printf 'CHILD-READY\\n'; while [ ! -f %q ]; do sleep 0.02; done; exit 0", childPIDFile, relFile),
	})
	if err := helperCmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helperCmd.Wait()

	b, err := os.ReadFile(childPIDFile)
	if err != nil {
		t.Fatal(err)
	}
	childPID, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	t.Cleanup(func() {
		if p, err := os.FindProcess(childPID); err == nil {
			_ = p.Kill()
		}
	})

	// Harness 2 adopts, observes leader exit, fails post-exit cleanup, and persists GroupProof.
	cleanupFailed := make(chan struct{}, 1)
	exec2 := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		stopAdoptedGroupAfterExit: func(proof processGroupProof) error {
			select {
			case cleanupFailed <- struct{}{}:
			default:
			}
			return errors.New("injected persistent EMFILE during harness 2")
		},
	}
	exec2.SwitchSession(outID)
	if _, err := exec2.RecoverSessionJobs(outID, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	job2 := exec2.registry().Get(meta.JobID)
	if err := os.WriteFile(relFile, []byte("go\n"), 0644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cleanupFailed:
	case <-time.After(4 * time.Second):
		t.Fatal("harness 2 did not reach cleanup")
	}
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline) && job2.Snapshot().WaitError == ""; {
		time.Sleep(15 * time.Millisecond)
	}
	// Simulate harness 2 crash via CloseJobs (which also fails cleanup and leaves persisted record running with GroupProof).
	_ = exec2.CloseJobs(context.Background())

	// Harness 3 starts while cleanup still fails once on recovery: must stay JobRunning
	// (NOT JobUnknown!), and subsequent StopJob must kill childPID and finish JobDone.
	var mu3 sync.Mutex
	failRecover := true
	exec3 := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		stopAdoptedGroupAfterExit: func(proof processGroupProof) error {
			mu3.Lock()
			fail := failRecover
			mu3.Unlock()
			if fail {
				return errors.New("transient EMFILE on harness 3 startup")
			}
			return stopAdoptedProcessGroupAfterExit(proof)
		},
	}
	exec3.SwitchSession(outID)
	defer exec3.CloseJobs(context.Background())

	rec3, err := exec3.RecoverSessionJobs(outID, nil, nil, nil)
	if err != nil || len(rec3) != 1 || rec3[0].Status != JobRunning {
		t.Fatalf("harness 3 recovered = %+v, err=%v; want JobRunning", rec3, err)
	}
	job3 := exec3.registry().Get(meta.JobID)

	mu3.Lock()
	failRecover = false
	mu3.Unlock()

	res, stopErr := exec3.StopJob(meta.JobID)
	if stopErr != nil {
		t.Fatalf("harness 3 StopJob failed: %v (%s)", stopErr, res.Text)
	}
	if job3.Status() != JobDone {
		t.Fatalf("harness 3 job status = %q, want done", job3.Status())
	}
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline) && inspectProcess(childPID).Alive; {
		time.Sleep(20 * time.Millisecond)
	}
	if inspectProcess(childPID).Alive {
		t.Fatalf("child pid %d survived cleanup after second restart", childPID)
	}
}

func TestCrashRecoveryPendingPersistedBeforeCleanupAndOrphanSurfacesExitedLeader(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-pending-on-entry"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	childPIDFile := filepath.Join(root, "child.pid")
	relFile := filepath.Join(root, "leader.rel")

	helperCmd, meta := spawnCrashHelper(t, map[string]string{
		"GMH_HELPER_ROOT":      root,
		"GMH_HELPER_OUTDIR":    outDir,
		"GMH_HELPER_JOBSDIR":   jobsDir,
		"GMH_HELPER_OUTID":     outID,
		"GMH_HELPER_WAIT_TEXT": "CHILD-READY",
		"GMH_HELPER_CMD":       fmt.Sprintf("sleep 30 & echo $! > %q; printf 'CHILD-READY\\n'; while [ ! -f %q ]; do sleep 0.02; done; exit 0", childPIDFile, relFile),
	})
	if err := helperCmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helperCmd.Wait()

	b, err := os.ReadFile(childPIDFile)
	if err != nil {
		t.Fatal(err)
	}
	childPID, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	t.Cleanup(func() {
		if p, err := os.FindProcess(childPID); err == nil {
			_ = p.Kill()
		}
	})

	// Check that while leader exits and cleanup enters its VERY FIRST call, the
	// on-disk snapshot ALREADY has GroupProof.CleanupPending == true, and orphan
	// scanning surfaces the exited-leader pending group while childPID is alive.
	enteredCleanup := make(chan struct{})
	releaseCleanup := make(chan struct{})
	var cleanupOnce sync.Once
	exec2 := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		stopAdoptedGroupAfterExit: func(proof processGroupProof) error {
			cleanupOnce.Do(func() {
				close(enteredCleanup)
				<-releaseCleanup
			})
			return errors.New("still blocked")
		},
	}
	exec2.SwitchSession(outID)
	defer exec2.CloseJobs(context.Background())

	if _, err := exec2.RecoverSessionJobs(outID, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(relFile, []byte("go\n"), 0644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-enteredCleanup:
	case <-time.After(4 * time.Second):
		t.Fatal("cleanup did not enter")
	}

	// Simulate crashing INSIDE the first cleanup invocation before stopAdoptedGroupAfterExit returns.
	onDisk, err := loadPersistedJobs(jobsDir)
	if err != nil || len(onDisk) != 1 || onDisk[0].GroupProof == nil || !onDisk[0].GroupProof.CleanupPending {
		t.Fatalf("on-disk job missing persisted CleanupPending before cleanup invocation: %+v, err=%v", onDisk, err)
	}

	// Cross-session orphan inspection must surface this exited-leader pending group.
	orphans, err := FindOrphanedRunningJobs(jobsDir, outID, outDir)
	if err != nil || len(orphans) != 1 || orphans[0].ID != meta.JobID {
		t.Fatalf("FindOrphanedRunningJobs missed exited-leader pending group: %+v, err=%v", orphans, err)
	}

	// Reopening from the on-disk snapshot in a third executor must NOT mark JobUnknown;
	// it stops the surviving child cleanly and emits exactly one completion audit.
	close(releaseCleanup)
	var auditMu sync.Mutex
	var audits3 []AuditEntry
	exec3 := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		Audit: func(e AuditEntry) {
			auditMu.Lock()
			audits3 = append(audits3, e)
			auditMu.Unlock()
		},
	}
	exec3.SwitchSession(outID)
	defer exec3.CloseJobs(context.Background())

	rec3, err := exec3.RecoverSessionJobs(outID, nil, nil, nil)
	if err != nil || len(rec3) != 1 || rec3[0].Status != JobDone {
		t.Fatalf("harness 3 recovery from first-entry snapshot = %+v, err=%v; want JobDone", rec3, err)
	}
	if inspectProcess(childPID).Alive {
		t.Fatalf("child pid %d survived recovery cleanup", childPID)
	}
	auditMu.Lock()
	auditCount := len(audits3)
	auditMu.Unlock()
	if auditCount != 1 {
		t.Fatalf("audit count = %d, want 1", auditCount)
	}
}

func TestCrashRecoveryMonitorAndStopJobEmitSingleAudit(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-single-audit"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	relFile := filepath.Join(root, "rel")

	helperCmd, meta := spawnCrashHelper(t, map[string]string{
		"GMH_HELPER_ROOT":      root,
		"GMH_HELPER_OUTDIR":    outDir,
		"GMH_HELPER_JOBSDIR":   jobsDir,
		"GMH_HELPER_OUTID":     outID,
		"GMH_HELPER_WAIT_TEXT": "READY",
		"GMH_HELPER_CMD":       fmt.Sprintf("printf 'READY\\n'; while [ ! -f %q ]; do sleep 0.02; done; exit 0", relFile),
	})
	if err := helperCmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helperCmd.Wait()

	var auditMu sync.Mutex
	var audits []AuditEntry
	inAudit := make(chan struct{})
	releaseAudit := make(chan struct{})
	var auditOnce sync.Once

	exec2 := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		Audit: func(e AuditEntry) {
			auditOnce.Do(func() {
				close(inAudit)
				<-releaseAudit
			})
			auditMu.Lock()
			audits = append(audits, e)
			auditMu.Unlock()
		},
	}
	exec2.SwitchSession(outID)
	defer exec2.CloseJobs(context.Background())

	if _, err := exec2.RecoverSessionJobs(outID, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(relFile, []byte("go\n"), 0644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-inAudit:
	case <-time.After(4 * time.Second):
		t.Fatal("monitor did not reach audit")
	}

	// Call StopJob concurrently while monitor is inside audit callback; StopJob must
	// not emit a second audit entry because terminal ownership was already claimed.
	stopDone := make(chan error, 1)
	go func() {
		_, err := exec2.StopJob(meta.JobID)
		stopDone <- err
	}()
	time.Sleep(30 * time.Millisecond)
	close(releaseAudit)
	if err := <-stopDone; err != nil {
		t.Fatalf("concurrent StopJob err = %v", err)
	}

	auditMu.Lock()
	got := len(audits)
	auditMu.Unlock()
	if got != 1 {
		t.Fatalf("got %d audit entries across monitor + concurrent StopJob, want exactly 1", got)
	}
}

func TestCrashRecoveryLeaderExitsBeforeResumePersistsPendingBeforeCleanup(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-exit-before-resume"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	childPIDFile := filepath.Join(root, "child.pid")
	relFile := filepath.Join(root, "leader.rel")

	helperCmd, meta := spawnCrashHelper(t, map[string]string{
		"GMH_HELPER_ROOT":      root,
		"GMH_HELPER_OUTDIR":    outDir,
		"GMH_HELPER_JOBSDIR":   jobsDir,
		"GMH_HELPER_OUTID":     outID,
		"GMH_HELPER_WAIT_TEXT": "CHILD-READY",
		"GMH_HELPER_CMD":       fmt.Sprintf("sleep 30 & echo $! > %q; printf 'CHILD-READY\\n'; while [ ! -f %q ]; do sleep 0.02; done; exit 0", childPIDFile, relFile),
	})
	if err := helperCmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helperCmd.Wait()

	b, err := os.ReadFile(childPIDFile)
	if err != nil {
		t.Fatal(err)
	}
	childPID, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	t.Cleanup(func() {
		if p, err := os.FindProcess(childPID); err == nil {
			_ = p.Kill()
		}
	})

	// Let leader exit BEFORE first resume while childPID remains alive.
	if err := os.WriteFile(relFile, []byte("go\n"), 0644); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		if _, _, alive := ProcessIdentity(meta.PID); !alive {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	var diskCheckErr error
	exec2 := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		stopAdoptedGroupAfterExit: func(proof processGroupProof) error {
			onDisk, err := loadPersistedJobs(jobsDir)
			if err != nil || len(onDisk) != 1 || onDisk[0].GroupProof == nil || !onDisk[0].GroupProof.CleanupPending || onDisk[0].GroupProof.ExitObservedAt.IsZero() {
				diskCheckErr = fmt.Errorf("missing CleanupPending/ExitObservedAt on disk inside first cleanup call: %+v, err=%v", onDisk, err)
			}
			return stopAdoptedProcessGroupAfterExit(proof)
		},
	}
	exec2.SwitchSession(outID)
	defer exec2.CloseJobs(context.Background())

	rec, err := exec2.RecoverSessionJobs(outID, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if diskCheckErr != nil {
		t.Fatal(diskCheckErr)
	}
	if len(rec) != 1 || rec[0].Status != JobDone {
		t.Fatalf("recovery = %+v, want JobDone after cleaning surviving child", rec)
	}
	if inspectProcess(childPID).Alive {
		t.Fatalf("child pid %d survived recovery cleanup", childPID)
	}
}

func TestCrashRecoveryCloseJobsWaitsForAdoptedCompletionAudit(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-close-awaits-audit"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	relFile := filepath.Join(root, "rel")

	helperCmd, _ := spawnCrashHelper(t, map[string]string{
		"GMH_HELPER_ROOT":      root,
		"GMH_HELPER_OUTDIR":    outDir,
		"GMH_HELPER_JOBSDIR":   jobsDir,
		"GMH_HELPER_OUTID":     outID,
		"GMH_HELPER_WAIT_TEXT": "READY",
		"GMH_HELPER_CMD":       fmt.Sprintf("printf 'READY\\n'; while [ ! -f %q ]; do sleep 0.02; done; exit 0", relFile),
	})
	if err := helperCmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helperCmd.Wait()

	inAudit := make(chan struct{})
	releaseAudit := make(chan struct{})
	var auditOnce sync.Once
	var auditFinished bool
	var auditMu sync.Mutex

	exec2 := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		Audit: func(e AuditEntry) {
			auditOnce.Do(func() {
				close(inAudit)
				<-releaseAudit
			})
			auditMu.Lock()
			auditFinished = true
			auditMu.Unlock()
		},
	}
	exec2.SwitchSession(outID)

	if _, err := exec2.RecoverSessionJobs(outID, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(relFile, []byte("go\n"), 0644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-inAudit:
	case <-time.After(4 * time.Second):
		t.Fatal("monitor did not reach audit")
	}

	closeDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		closeDone <- exec2.CloseJobs(ctx)
	}()

	select {
	case err := <-closeDone:
		close(releaseAudit)
		t.Fatalf("CloseJobs returned early while adopted audit callback was blocked (err=%v)", err)
	case <-time.After(60 * time.Millisecond):
	}

	close(releaseAudit)
	if err := <-closeDone; err != nil {
		t.Fatalf("CloseJobs failed: %v", err)
	}
	auditMu.Lock()
	done := auditFinished
	auditMu.Unlock()
	if !done {
		t.Fatal("CloseJobs returned before audit finished")
	}
}

func TestCrashRecoveryCloseJobsWaitsForStopJobAuditAfterMonitorClosed(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-close-awaits-stop-audit"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	relFile := filepath.Join(root, "rel")

	helperCmd, _ := spawnCrashHelper(t, map[string]string{
		"GMH_HELPER_ROOT":      root,
		"GMH_HELPER_OUTDIR":    outDir,
		"GMH_HELPER_JOBSDIR":   jobsDir,
		"GMH_HELPER_OUTID":     outID,
		"GMH_HELPER_WAIT_TEXT": "READY",
		"GMH_HELPER_CMD":       fmt.Sprintf("printf 'READY\\n'; while [ ! -f %q ]; do sleep 0.02; done; exit 0", relFile),
	})
	if err := helperCmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helperCmd.Wait()

	var stopCleanupAttempts atomic.Int32
	inAudit := make(chan struct{})
	releaseAudit := make(chan struct{})
	var auditOnce sync.Once
	var auditFinished atomic.Bool

	exec2 := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		stopAdoptedGroupAfterExit: func(proof processGroupProof) error {
			if stopCleanupAttempts.Add(1) == 1 {
				return errors.New("transient post-exit cleanup failure")
			}
			return stopAdoptedProcessGroupAfterExit(proof)
		},
		Audit: func(e AuditEntry) {
			auditOnce.Do(func() {
				close(inAudit)
				<-releaseAudit
			})
			auditFinished.Store(true)
		},
	}
	exec2.SwitchSession(outID)

	rec, err := exec2.RecoverSessionJobs(outID, nil, nil, nil)
	if err != nil || len(rec) != 1 {
		t.Fatalf("recovery = %+v, err=%v; want 1 job", rec, err)
	}
	job := exec2.registry().Get(rec[0].ID)
	if job == nil || job.monitorDone == nil {
		t.Fatalf("recovered job %q missing monitorDone", rec[0].ID)
	}

	// Trigger leader exit so the first post-exit cleanup fails and closes monitorDone
	// while the job stays running/stoppable.
	if err := os.WriteFile(relFile, []byte("go\n"), 0644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-job.monitorDone:
	case <-time.After(4 * time.Second):
		t.Fatal("monitor did not finish after injected post-exit cleanup failure")
	}

	stopDone := make(chan error, 1)
	go func() {
		_, serr := exec2.StopJob(job.ID)
		stopDone <- serr
	}()
	select {
	case <-inAudit:
	case <-time.After(4 * time.Second):
		t.Fatal("StopJob retry did not reach audit callback")
	}

	closeDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		closeDone <- exec2.CloseJobs(ctx)
	}()

	select {
	case cerr := <-closeDone:
		close(releaseAudit)
		t.Fatalf("CloseJobs returned early while StopJob audit was blocked after monitorDone closed (err=%v)", cerr)
	case <-time.After(60 * time.Millisecond):
	}

	close(releaseAudit)
	if cerr := <-closeDone; cerr != nil {
		t.Fatalf("CloseJobs failed: %v", cerr)
	}
	if serr := <-stopDone; serr != nil {
		t.Fatalf("StopJob failed: %v", serr)
	}
	if !auditFinished.Load() {
		t.Fatal("CloseJobs returned before StopJob audit finished")
	}
}

func TestCrashRecoveryCloseJobsHonorsDeadlineWhenCloseStopAuditBlocks(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-close-deadline-stop-audit"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	relFile := filepath.Join(root, "rel")

	helperCmd, _ := spawnCrashHelper(t, map[string]string{
		"GMH_HELPER_ROOT":      root,
		"GMH_HELPER_OUTDIR":    outDir,
		"GMH_HELPER_JOBSDIR":   jobsDir,
		"GMH_HELPER_OUTID":     outID,
		"GMH_HELPER_WAIT_TEXT": "READY",
		"GMH_HELPER_CMD":       fmt.Sprintf("printf 'READY\\n'; while [ ! -f %q ]; do sleep 0.02; done; exit 0", relFile),
	})
	if err := helperCmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helperCmd.Wait()

	var stopCleanupAttempts atomic.Int32
	inAudit := make(chan struct{})
	releaseAudit := make(chan struct{})
	var auditOnce sync.Once

	exec2 := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		stopAdoptedGroupAfterExit: func(proof processGroupProof) error {
			if stopCleanupAttempts.Add(1) == 1 {
				return errors.New("transient post-exit cleanup failure")
			}
			return stopAdoptedProcessGroupAfterExit(proof)
		},
		Audit: func(e AuditEntry) {
			auditOnce.Do(func() {
				close(inAudit)
				<-releaseAudit
			})
		},
	}
	t.Cleanup(func() {
		select {
		case <-releaseAudit:
		default:
			close(releaseAudit)
		}
		_ = exec2.CloseJobs(context.Background())
	})
	exec2.SwitchSession(outID)

	rec, err := exec2.RecoverSessionJobs(outID, nil, nil, nil)
	if err != nil || len(rec) != 1 {
		t.Fatalf("recovery = %+v, err=%v; want 1 job", rec, err)
	}
	job := exec2.registry().Get(rec[0].ID)
	if job == nil || job.monitorDone == nil {
		t.Fatalf("recovered job %q missing monitorDone", rec[0].ID)
	}

	if err := os.WriteFile(relFile, []byte("go\n"), 0644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-job.monitorDone:
	case <-time.After(4 * time.Second):
		t.Fatal("monitor did not finish after injected post-exit cleanup failure")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	start := time.Now()
	cerr := exec2.CloseJobs(ctx)
	elapsed := time.Since(start)
	if !errors.Is(cerr, context.DeadlineExceeded) {
		t.Fatalf("CloseJobs err = %v, want context.DeadlineExceeded", cerr)
	}
	if elapsed > 600*time.Millisecond {
		t.Fatalf("CloseJobs overran shutdown deadline: took %v (want ~120ms)", elapsed)
	}
	select {
	case <-inAudit:
	case <-time.After(time.Second):
		t.Fatal("CloseJobs did not initiate the stop retry audit")
	}
	close(releaseAudit)
	if ferr := exec2.CloseJobs(context.Background()); ferr != nil {
		t.Fatalf("follow-up CloseJobs failed: %v", ferr)
	}
}

func TestCrashRecoveryCloseJobsHonorsDeadlineWhenPersistBlocks(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-close-deadline-persist"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")

	exec1 := &Executor{Root: root, OutputDir: outDir, OutputID: outID, JobsDir: jobsDir}
	exec1.SwitchSession(outID)
	_, err := exec1.BashBackground(context.Background(), BashArgs{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("BashBackground: %v", err)
	}
	jobs := exec1.Jobs()
	if len(jobs) != 1 {
		t.Fatalf("expected 1 running job, got %d", len(jobs))
	}
	job := jobs[0]

	// Simulate a concurrent writer holding persistMu during fsync.
	job.persistMu.Lock()
	unlocked := false
	t.Cleanup(func() {
		if !unlocked {
			job.persistMu.Unlock()
		}
		_ = exec1.CloseJobs(context.Background())
	})

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	cerr := exec1.CloseJobs(ctx)
	elapsed := time.Since(start)
	if !errors.Is(cerr, context.DeadlineExceeded) {
		t.Fatalf("CloseJobs err = %v, want context.DeadlineExceeded", cerr)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("CloseJobs overran shutdown deadline while persistMu blocked: took %v (want ~100ms)", elapsed)
	}

	job.persistMu.Unlock()
	unlocked = true
	if ferr := exec1.CloseJobs(context.Background()); ferr != nil {
		t.Fatalf("follow-up CloseJobs failed: %v", ferr)
	}
}

func TestCrashRecoveryCorruptOversizedAndNonRegularRecordsDoNotBlockValidJob(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-corrupt-mixed"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	if err := os.MkdirAll(jobsDir, 0700); err != nil {
		t.Fatal(err)
	}

	pid, pgid, startToken := spawnLiveSleepGroup(t, "exec sleep 30")
	if err := savePersistedJob(jobsDir, PersistedJob{
		ID:             "bg-1",
		Started:        time.Now().Add(-time.Second),
		Command:        "exec sleep 30",
		Cwd:            root,
		OutputID:       outID,
		PID:            pid,
		PGID:           pgid,
		ProcessStarted: startToken,
		Status:         JobRunning,
	}); err != nil {
		t.Fatal(err)
	}

	// Corrupt JSON, oversized (>512 KiB), and non-regular (directory) entries.
	if err := os.WriteFile(filepath.Join(jobsDir, "corrupt.json"), []byte(`{"id":`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobsDir, "oversized.json"), []byte(strings.Repeat("x", maxPersistedJobReadBytes+1024)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(jobsDir, "dir.json"), 0700); err != nil {
		t.Fatal(err)
	}

	var audits []AuditEntry
	exec2 := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		Audit:     func(e AuditEntry) { audits = append(audits, e) },
	}
	exec2.SwitchSession(outID)
	defer exec2.CloseJobs(context.Background())

	// Also ensure checkpoint fallback still participates alongside surviving disk record.
	recovered, err := exec2.RecoverSessionJobs(outID, []checkpoint.Job{{
		ID:      "bg-cp",
		Started: time.Now().Add(-2 * time.Second),
		Command: "echo cp",
		Status:  checkpoint.Done,
	}}, nil, nil)
	if err != nil {
		t.Fatalf("RecoverSessionJobs failed on corrupt/oversized/non-regular entries: %v", err)
	}
	if len(recovered) != 2 {
		t.Fatalf("recovered len = %d, want 2: %+v", len(recovered), recovered)
	}
	var adoptedValid, recoveredCP bool
	for _, rj := range recovered {
		if rj.ID == "bg-1" && rj.Status == JobRunning && rj.Adopted {
			adoptedValid = true
		}
		if rj.ID == "bg-cp" && rj.Status == JobDone {
			recoveredCP = true
		}
	}
	if !adoptedValid || !recoveredCP {
		t.Fatalf("expected valid running job adopted and checkpoint job recovered, got %+v", recovered)
	}

	notices := exec2.DrainRecoveryNotices(outID)
	if len(notices) != 3 {
		t.Fatalf("DrainRecoveryNotices len = %d, want 3: %+v", len(notices), notices)
	}
	joined := ""
	for _, n := range notices {
		joined += n.Message + "\n"
	}
	for _, name := range []string{"corrupt.json", "oversized.json", "dir.json"} {
		if !strings.Contains(joined, name) {
			t.Fatalf("recovery notices missing %q: %q", name, joined)
		}
	}
	if len(audits) != 3 {
		t.Fatalf("expected 3 job_recovery_warning audit entries, got %+v", audits)
	}
	// Corrupt and oversized regular files should be quarantined out of jobsDir.
	if _, err := os.Stat(filepath.Join(jobsDir, "corrupt.json")); !os.IsNotExist(err) {
		t.Fatalf("expected corrupt.json to be quarantined, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(jobsDir, "oversized.json")); !os.IsNotExist(err) {
		t.Fatalf("expected oversized.json to be quarantined, stat err=%v", err)
	}
	qEntries, err := os.ReadDir(filepath.Join(jobsDir, persistedQuarantineDir))
	if err != nil || len(qEntries) != 2 {
		t.Fatalf("expected 2 quarantined files, got %+v, err=%v", qEntries, err)
	}
}

func TestPersistRecordBounds200KiBHeredocCommandAndReopens(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-200k-heredoc"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	marker := filepath.Join(root, "heredoc-output.txt")

	// Include <, >, & which standard json.Marshal expands 6x.
	payload := strings.Repeat("<tag>&amp;value>\n", 12000) // ~216 KiB
	cmd := fmt.Sprintf("cat <<'EOF' >%q\n%sEOF\nexec sleep 30", marker, payload)

	exec1 := &Executor{Root: root, OutputDir: outDir, OutputID: outID, JobsDir: jobsDir}
	exec1.SwitchSession(outID)
	job, err := exec1.BashBackground(context.Background(), BashArgs{
		Command:    cmd,
		Background: true,
	})
	if err != nil {
		t.Fatalf("BashBackground 200 KiB heredoc failed: %v", err)
	}
	t.Cleanup(func() {
		job.Cancel()
		_ = exec1.CloseJobs(context.Background())
	})

	// Confirm the 200 KiB heredoc actually launched and executed (not E2BIG).
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(marker); err == nil && len(data) == len(payload) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if data, err := os.ReadFile(marker); err != nil || len(data) != len(payload) {
		t.Fatalf("200 KiB heredoc did not produce expected marker output (len=%d want=%d, err=%v)", len(data), len(payload), err)
	}

	recPath := filepath.Join(jobsDir, safeJobRecordName(job.ID, job.Started))
	info, err := os.Stat(recPath)
	if err != nil {
		t.Fatalf("stat persisted record: %v", err)
	}
	if info.Size() > maxPersistedJobWriteBytes {
		t.Fatalf("persisted record size %d exceeds writer cap %d", info.Size(), maxPersistedJobWriteBytes)
	}

	records, err := loadPersistedJobs(jobsDir)
	if err != nil || len(records) != 1 {
		t.Fatalf("loadPersistedJobs = %+v, err=%v", records, err)
	}
	wantSum := sha256.Sum256([]byte(cmd))
	wantHex := hex.EncodeToString(wantSum[:])
	if records[0].CommandSHA256 != wantHex {
		t.Fatalf("CommandSHA256 = %q, want %q", records[0].CommandSHA256, wantHex)
	}
	if len(records[0].Command) > maxPersistedCommandBytes {
		t.Fatalf("persisted Command len = %d > %d", len(records[0].Command), maxPersistedCommandBytes)
	}

	exec2 := &Executor{Root: root, OutputDir: outDir, OutputID: outID, JobsDir: jobsDir}
	exec2.SwitchSession(outID)
	recovered, err := exec2.RecoverSessionJobs(outID, nil, nil, nil)
	if err != nil || len(recovered) != 1 {
		_ = exec2.CloseJobs(context.Background())
		t.Fatalf("RecoverSessionJobs = %+v, err=%v", recovered, err)
	}
	if recovered[0].ID != job.ID || recovered[0].Status != JobRunning || !recovered[0].Adopted {
		_ = exec2.CloseJobs(context.Background())
		t.Fatalf("unexpected recovered job for 200 KiB heredoc: %+v", recovered[0])
	}

	// Trigger a second persist on the recovered job and verify the full-command
	// hash is preserved (never overwritten with a hash of the truncated command).
	recoveredJob := exec2.Jobs()[0]
	recoveredJob.MarkAdoptionNoticed()
	if err := exec2.CloseJobs(context.Background()); err != nil {
		t.Fatalf("exec2.CloseJobs: %v", err)
	}
	exec3 := &Executor{Root: root, OutputDir: outDir, OutputID: outID, JobsDir: jobsDir}
	exec3.SwitchSession(outID)
	defer exec3.CloseJobs(context.Background())
	if _, err := exec3.RecoverSessionJobs(outID, nil, nil, nil); err != nil {
		t.Fatalf("second reopen failed: %v", err)
	}
	if got := exec3.Jobs()[0].Snapshot().CommandSHA256; got != wantHex {
		t.Fatalf("second reopen CommandSHA256 = %q, want full-command digest %q", got, wantHex)
	}
	recordsAfter, err := loadPersistedJobs(jobsDir)
	if err != nil || len(recordsAfter) != 1 || recordsAfter[0].CommandSHA256 != wantHex {
		t.Fatalf("persisted record after recovery overwrite = %+v, err=%v, want %q", recordsAfter, err, wantHex)
	}
}

func TestPersistFailureReportedAndRetriedOnNextStateChange(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-unwritable-jobsdir"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	// Place a regular file at jobsDir so MkdirAll / OpenRoot fails deterministically (even as root).
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
	if err := os.MkdirAll(filepath.Dir(jobsDir), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jobsDir, []byte("not-a-dir"), 0600); err != nil {
		t.Fatal(err)
	}

	// Capture stderr to verify stderr reporting.
	origStderr := os.Stderr
	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = wPipe
	stderrDone := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(rPipe)
		stderrDone <- string(b)
	}()

	var audits []AuditEntry
	var notices []JobNotice
	var noticeMu sync.Mutex
	exec1 := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		Audit: func(e AuditEntry) {
			noticeMu.Lock()
			audits = append(audits, e)
			noticeMu.Unlock()
		},
		OnNotice: func(n JobNotice) {
			noticeMu.Lock()
			notices = append(notices, n)
			noticeMu.Unlock()
		},
	}
	exec1.SwitchSession(outID)

	job, err := exec1.BashBackground(context.Background(), BashArgs{
		Command:    "exec sleep 30",
		Background: true,
	})
	if err != nil {
		_ = wPipe.Close()
		os.Stderr = origStderr
		t.Fatalf("BashBackground should continue when JobsDir is unwritable, got err=%v", err)
	}
	t.Cleanup(func() {
		job.Cancel()
		_ = exec1.CloseJobs(context.Background())
	})

	_ = wPipe.Close()
	os.Stderr = origStderr
	stderrText := <-stderrDone

	if !strings.Contains(stderrText, "failed to save background job record "+job.ID) {
		t.Fatalf("stderr missing persist error notice: %q", stderrText)
	}
	noticeMu.Lock()
	gotAudits := append([]AuditEntry(nil), audits...)
	gotNotices := append([]JobNotice(nil), notices...)
	noticeMu.Unlock()
	if len(gotNotices) == 0 || gotNotices[0].Kind != "job_persist_error" || gotNotices[0].JobID != job.ID {
		t.Fatalf("expected OnNotice job_persist_error for %s, got %+v", job.ID, gotNotices)
	}
	foundPersistAudit := false
	for _, a := range gotAudits {
		if a.Kind == "job_persist_error" && strings.Contains(a.Error, job.ID) {
			foundPersistAudit = true
		}
	}
	if !foundPersistAudit {
		t.Fatalf("expected job_persist_error in audit log, got %+v", gotAudits)
	}

	// Restore jobsDir to writable and trigger next state change: CancelErr + MarkDelivered.
	if err := os.Remove(jobsDir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(jobsDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := job.CancelErr(); err != nil {
		t.Fatalf("CancelErr: %v", err)
	}
	select {
	case <-job.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for cancelled job")
	}
	job.MarkDelivered()

	records, err := loadPersistedJobs(jobsDir)
	if err != nil || len(records) != 1 {
		t.Fatalf("expected retried persist after jobsDir recovered, got %+v, err=%v", records, err)
	}
	if records[0].ID != job.ID || records[0].Status != JobDone || !records[0].Delivered {
		t.Fatalf("unexpected retried persisted job record: %+v", records[0])
	}
}

func TestCrashInjectedBetweenStartAndFirstRunningPersist(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-start-crash"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")

	var killedPID int
	var startingOnDisk []PersistedJob
	crashInjected := errors.New("simulated crash between Start and running persist")
	exec1 := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		beforeJobPublish: func() {
			recs, err := loadPersistedJobs(jobsDir)
			if err == nil {
				startingOnDisk = recs
			}
			// Simulate abrupt process crash right before registry publish and JobRunning persist.
			panic(crashInjected)
		},
	}
	exec1.SwitchSession(outID)

	func() {
		defer func() {
			r := recover()
			if r != crashInjected {
				t.Fatalf("unexpected panic value: %v", r)
			}
		}()
		_, _ = exec1.BashBackground(context.Background(), BashArgs{
			Command:    "sleep 30",
			Background: true,
		})
	}()
	_ = killedPID

	if len(startingOnDisk) != 1 || startingOnDisk[0].Status != JobStarting || startingOnDisk[0].ID != "bg-1" {
		t.Fatalf("expected JobStarting record on disk between Start and running persist, got %+v", startingOnDisk)
	}

	// Reopen in a fresh Executor: the interrupted starting job must be explicitly recovered/reported.
	exec2 := &Executor{Root: root, OutputDir: outDir, OutputID: outID, JobsDir: jobsDir}
	exec2.SwitchSession(outID)
	defer exec2.CloseJobs(context.Background())

	recovered, err := exec2.RecoverSessionJobs(outID, nil, nil, nil)
	if err != nil {
		t.Fatalf("RecoverSessionJobs after start-window crash failed: %v", err)
	}
	if len(recovered) != 1 {
		t.Fatalf("recovered len = %d, want 1: %+v", len(recovered), recovered)
	}
	if recovered[0].ID != "bg-1" || recovered[0].Status != JobUnknown || !strings.Contains(recovered[0].Reason, "starting") {
		t.Fatalf("expected explicit JobUnknown recovery for interrupted starting job, got %+v", recovered[0])
	}
}

func TestPersistFailedDeletionRetriedOnNextStateChange(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod 0500 does not prevent root unlink")
	}
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-delete-retry"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")

	var notices []JobNotice
	var noticeMu sync.Mutex
	exec1 := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		OnNotice: func(n JobNotice) {
			noticeMu.Lock()
			notices = append(notices, n)
			noticeMu.Unlock()
		},
	}
	exec1.SwitchSession(outID)
	defer func() {
		_ = os.Chmod(jobsDir, 0700)
		_ = exec1.CloseJobs(context.Background())
	}()

	fgJob, err := exec1.BashForeground(context.Background(), BashArgs{Command: "echo quick"})
	if err != nil {
		t.Fatalf("BashForeground: %v", err)
	}
	select {
	case <-fgJob.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for foreground job")
	}

	// Make jobsDir read-only so ForgetJob cannot unlink the foreground job record.
	if err := os.Chmod(jobsDir, 0500); err != nil {
		t.Fatal(err)
	}
	exec1.ForgetJob(fgJob)

	noticeMu.Lock()
	gotNotices := append([]JobNotice(nil), notices...)
	noticeMu.Unlock()
	if len(gotNotices) == 0 || !strings.Contains(gotNotices[0].Message, "remove") {
		t.Fatalf("expected remove persistence failure notice, got %+v", gotNotices)
	}
	staleRecords, err := loadPersistedJobs(jobsDir)
	if err != nil || len(staleRecords) != 1 {
		t.Fatalf("expected stale record to remain while jobsDir read-only, got %+v, err=%v", staleRecords, err)
	}

	// Restore permissions and trigger a subsequent job state change: pending delete must be retried.
	if err := os.Chmod(jobsDir, 0700); err != nil {
		t.Fatal(err)
	}
	nextJob, err := exec1.BashForeground(context.Background(), BashArgs{Command: "echo next"})
	if err != nil {
		t.Fatalf("second BashForeground: %v", err)
	}
	select {
	case <-nextJob.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for second foreground job")
	}
	exec1.ForgetJob(nextJob)

	afterRecords, err := loadPersistedJobs(jobsDir)
	if err != nil || len(afterRecords) != 0 {
		t.Fatalf("expected pending delete to be retried and clear stale record, got %+v, err=%v", afterRecords, err)
	}
}

func TestPersistDeleteRetriesDirSyncAfterUnlinkAndCloseJobsHonorsDeadline(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-sync-retry-delete"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")

	var failSync atomic.Bool
	var syncCalls atomic.Int32
	origSync := syncJobsRootDirFn
	syncJobsRootDirFn = func(r *os.Root) error {
		syncCalls.Add(1)
		if failSync.Load() {
			return errors.New("injected dir sync error")
		}
		return origSync(r)
	}
	t.Cleanup(func() { syncJobsRootDirFn = origSync })

	var blockAudit atomic.Bool
	inAudit := make(chan struct{})
	releaseAudit := make(chan struct{})
	var closeInAuditOnce sync.Once
	exec1 := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		Audit: func(e AuditEntry) {
			if e.Kind == "job_persist_error" && blockAudit.Load() {
				closeInAuditOnce.Do(func() { close(inAudit) })
				<-releaseAudit
			}
		},
	}
	exec1.SwitchSession(outID)

	fgJob, err := exec1.BashForeground(context.Background(), BashArgs{Command: "echo sync-test"})
	if err != nil {
		t.Fatalf("BashForeground: %v", err)
	}
	select {
	case <-fgJob.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for foreground job")
	}

	// Inject dir sync failure right after unlink succeeds during ForgetJob.
	failSync.Store(true)
	exec1.ForgetJob(fgJob)
	exec1.deleteMu.Lock()
	pendingCount := len(exec1.pendingDeletes)
	exec1.deleteMu.Unlock()
	if pendingCount != 1 {
		t.Fatalf("expected 1 pending delete after dir sync failure, got %d", pendingCount)
	}

	// Next retry while sync still fails must STILL attempt sync even though the file is absent.
	beforeCalls := syncCalls.Load()
	exec1.retryPendingDeletesIfIdle()
	if syncCalls.Load() <= beforeCalls {
		t.Fatal("expected retryPendingDeletesIfIdle to retry directory sync when unlinked file is already absent")
	}

	// If retryPendingDeletes's audit callback blocks during CloseJobs, CloseJobs must honor ctx deadline.
	blockAudit.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	cerr := exec1.CloseJobs(ctx)
	elapsed := time.Since(start)
	if !errors.Is(cerr, context.DeadlineExceeded) {
		close(releaseAudit)
		t.Fatalf("CloseJobs err = %v, want context.DeadlineExceeded", cerr)
	}
	if elapsed > 600*time.Millisecond {
		close(releaseAudit)
		t.Fatalf("CloseJobs overran deadline: %v", elapsed)
	}
	select {
	case <-inAudit:
	case <-time.After(time.Second):
		close(releaseAudit)
		t.Fatal("timed out waiting for retryPendingDeletes to enter Audit")
	}
	// A follow-up CloseJobs while the previous retry is still in flight must
	// also wait for it within its own deadline rather than returning nil early.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel2()
	if cerr2 := exec1.CloseJobs(ctx2); !errors.Is(cerr2, context.DeadlineExceeded) {
		close(releaseAudit)
		t.Fatalf("second CloseJobs while first retry still blocked = %v, want context.DeadlineExceeded", cerr2)
	}
	blockAudit.Store(false)
	close(releaseAudit)

	// Clear sync failure and verify retry drains pendingDeletes cleanly.
	failSync.Store(false)
	if ferr := exec1.CloseJobs(context.Background()); ferr != nil {
		t.Fatalf("follow-up CloseJobs failed: %v", ferr)
	}
	exec1.deleteMu.Lock()
	remaining := len(exec1.pendingDeletes)
	exec1.deleteMu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected pendingDeletes to drain after sync recovered, got %d", remaining)
	}
}

func TestPersistSavePublishedBeforeSyncFailureStillRetriesDeletion(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-published-sync-fail"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")

	var failSync atomic.Bool
	failSync.Store(true)
	origSync := syncJobsRootDirFn
	syncJobsRootDirFn = func(r *os.Root) error {
		if failSync.Load() {
			return errors.New("injected dir sync failure")
		}
		return origSync(r)
	}
	t.Cleanup(func() { syncJobsRootDirFn = origSync })

	var notices []JobNotice
	var noticeMu sync.Mutex
	exec1 := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		OnNotice: func(n JobNotice) {
			noticeMu.Lock()
			notices = append(notices, n)
			noticeMu.Unlock()
		},
	}
	exec1.SwitchSession(outID)

	// Every save renames/publishes the record on disk before sync fails.
	fgJob, err := exec1.BashForeground(context.Background(), BashArgs{Command: "echo published"})
	if err != nil {
		t.Fatalf("BashForeground: %v", err)
	}
	select {
	case <-fgJob.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for foreground job")
	}

	// ForgetJob while sync still fails must notice the remove sync failure and
	// queue the pending deletion retry (not silently discard it).
	exec1.ForgetJob(fgJob)
	exec1.deleteMu.Lock()
	pendingCount := len(exec1.pendingDeletes)
	exec1.deleteMu.Unlock()
	if pendingCount != 1 {
		t.Fatalf("expected 1 pending delete when ForgetJob fails sync after published save, got %d", pendingCount)
	}
	noticeMu.Lock()
	sawRemoveNotice := false
	for _, n := range notices {
		if strings.Contains(n.Message, "remove") {
			sawRemoveNotice = true
			break
		}
	}
	noticeMu.Unlock()
	if !sawRemoveNotice {
		t.Fatalf("expected remove notice after ForgetJob sync failure, got %+v", notices)
	}

	failSync.Store(false)
	if err := exec1.CloseJobs(context.Background()); err != nil {
		t.Fatalf("CloseJobs: %v", err)
	}
	exec1.deleteMu.Lock()
	remaining := len(exec1.pendingDeletes)
	exec1.deleteMu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected pendingDeletes to drain after sync recovered, got %d", remaining)
	}
}

func TestPersistDeleteRetryNoticeCallingSwitchSessionDoesNotDeadlock(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-delete-notice-switch"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")

	var failSync atomic.Bool
	origSync := syncJobsRootDirFn
	syncJobsRootDirFn = func(r *os.Root) error {
		if failSync.Load() {
			return errors.New("injected dir sync error")
		}
		return origSync(r)
	}
	t.Cleanup(func() { syncJobsRootDirFn = origSync })

	var exec1 *Executor
	var switched atomic.Bool
	exec1 = &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		OnNotice: func(n JobNotice) {
			if strings.Contains(n.Message, "remove") && switched.CompareAndSwap(false, true) {
				exec1.SwitchSession("sess-other")
			}
		},
	}
	exec1.SwitchSession(outID)

	fgJob, err := exec1.BashForeground(context.Background(), BashArgs{Command: "echo switch-test"})
	if err != nil {
		t.Fatalf("BashForeground: %v", err)
	}
	select {
	case <-fgJob.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for foreground job")
	}

	failSync.Store(true)
	exec1.ForgetJob(fgJob)

	// Clear switched so OnNotice calls SwitchSession during CloseJobs's retry pass.
	switched.Store(false)
	done := make(chan error, 1)
	go func() {
		done <- exec1.CloseJobs(context.Background())
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("CloseJobs failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("deadlock: CloseJobs blocked when delete-retry OnNotice called SwitchSession")
	}
}

func TestPersistForgettingUnchangedRecoveredDiskRecordRetainsDeletionRetry(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-forget-recovered"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")

	if err := savePersistedJob(jobsDir, PersistedJob{
		ID:        "bg-1",
		Started:   time.Now().Add(-time.Minute),
		Command:   "echo done",
		Cwd:       root,
		OutputID:  outID,
		Status:    JobDone,
		Delivered: true,
	}); err != nil {
		t.Fatal(err)
	}

	var failSync atomic.Bool
	origSync := syncJobsRootDirFn
	syncJobsRootDirFn = func(r *os.Root) error {
		if failSync.Load() {
			return errors.New("injected dir sync failure")
		}
		return origSync(r)
	}
	t.Cleanup(func() { syncJobsRootDirFn = origSync })

	var notices []JobNotice
	var noticeMu sync.Mutex
	exec2 := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		OnNotice: func(n JobNotice) {
			noticeMu.Lock()
			notices = append(notices, n)
			noticeMu.Unlock()
		},
	}
	exec2.SwitchSession(outID)
	recovered, err := exec2.RecoverSessionJobs(outID, nil, nil, nil)
	if err != nil || len(recovered) != 1 {
		t.Fatalf("RecoverSessionJobs = %+v, err=%v", recovered, err)
	}

	// Unchanged completed record was not rewritten during recovery, yet
	// forgetting it while sync fails must report the error and queue retry.
	failSync.Store(true)
	exec2.ForgetJob(exec2.Jobs()[0])

	exec2.deleteMu.Lock()
	pending := len(exec2.pendingDeletes)
	exec2.deleteMu.Unlock()
	if pending != 1 {
		t.Fatalf("expected 1 pending delete for forgotten recovered disk record, got %d", pending)
	}
	noticeMu.Lock()
	sawRemove := false
	for _, n := range notices {
		if strings.Contains(n.Message, "remove") {
			sawRemove = true
			break
		}
	}
	noticeMu.Unlock()
	if !sawRemove {
		t.Fatalf("expected remove notice for forgotten recovered disk record, got %+v", notices)
	}

	failSync.Store(false)
	if err := exec2.CloseJobs(context.Background()); err != nil {
		t.Fatalf("CloseJobs: %v", err)
	}
	exec2.deleteMu.Lock()
	remaining := len(exec2.pendingDeletes)
	exec2.deleteMu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected pendingDeletes to drain after sync recovered, got %d", remaining)
	}
}

func TestPersistRecoverSessionJobsExcludesInFlightPendingDeletes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX directory permissions used to hold unlink until in-flight retry")
	}
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-1"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")

	blockerStarted := time.Now().Add(-2 * time.Minute)
	fgStarted := time.Now().Add(-time.Minute)
	blockerDir := t.TempDir()
	if err := savePersistedJob(blockerDir, PersistedJob{
		ID:       "blocker-1",
		Started:  blockerStarted,
		Command:  "echo blocker",
		Cwd:      root,
		OutputID: outID,
		Status:   JobDone,
	}); err != nil {
		t.Fatal(err)
	}
	if err := savePersistedJob(jobsDir, PersistedJob{
		ID:        "fg-1",
		Started:   fgStarted,
		Command:   "echo forgotten",
		Cwd:       root,
		OutputID:  outID,
		Status:    JobDone,
		Delivered: false,
	}); err != nil {
		t.Fatal(err)
	}

	// Hold blockerDir un-writable so the first item in deleteRetry fails and hits Audit.
	if err := os.Chmod(blockerDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(blockerDir, 0o755) })

	inRetry := make(chan struct{})
	unblockRetry := make(chan struct{})
	var inRetryOnce sync.Once

	e := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		Audit: func(entry AuditEntry) {
			if strings.Contains(entry.Error, "remove") {
				inRetryOnce.Do(func() { close(inRetry) })
				<-unblockRetry
			}
		},
	}
	e.SwitchSession(outID)
	e.queuePendingDelete(pendingJobDelete{
		jobsDir:   blockerDir,
		id:        "blocker-1",
		started:   blockerStarted,
		sessionID: "sess-other",
		audit:     e.Audit,
	})
	e.queuePendingDelete(pendingJobDelete{
		jobsDir:   jobsDir,
		id:        "fg-1",
		started:   fgStarted,
		sessionID: outID,
		audit:     e.Audit,
	})

	retryDone := make(chan struct{})
	go func() {
		defer close(retryDone)
		e.SwitchSession("sess-2")
	}()

	select {
	case <-inRetry:
	case <-time.After(3 * time.Second):
		close(unblockRetry)
		t.Fatal("timed out waiting for delete retry to enter Audit")
	}

	// Recover sess-1 while deleteRetry is active and before fg-1 is unlinked:
	// recovery must return without blocking on deleteRetry and must exclude fg-1.
	recovered, err := e.RecoverSessionJobs(outID, nil, nil, nil)
	if err != nil {
		close(unblockRetry)
		<-retryDone
		t.Fatalf("RecoverSessionJobs: %v", err)
	}
	if len(recovered) != 0 {
		close(unblockRetry)
		<-retryDone
		t.Fatalf("expected forgotten job in active deleteRetry to be excluded from recovery, got %+v", recovered)
	}
	e.jobsMu.Lock()
	sess1Reg := e.sessionJobs[outID]
	e.jobsMu.Unlock()
	if sess1Reg != nil && len(sess1Reg.List()) != 0 {
		close(unblockRetry)
		<-retryDone
		t.Fatalf("expected no jobs registered for %s, got %+v", outID, sess1Reg.List())
	}

	// Unblock retry and finish deleting both pending records.
	_ = os.Chmod(blockerDir, 0o755)
	close(unblockRetry)
	<-retryDone
	if err := e.CloseJobs(context.Background()); err != nil {
		t.Fatalf("CloseJobs: %v", err)
	}
	left, err := loadPersistedJobs(jobsDir)
	if err != nil {
		t.Fatalf("loadPersistedJobs: %v", err)
	}
	if len(left) != 0 {
		t.Fatalf("expected fg-1 to be unlinked by delete retry, found %+v", left)
	}
}

func TestPersistRecoverSessionJobsDoesNotStallWhenDeleteRetryNoticeBlocks(t *testing.T) {
	root := t.TempDir()
	sessionBase := t.TempDir()
	outID := "sess-recover-no-stall"
	outDir := filepath.Join(sessionBase, outID, "bash-output")
	jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")

	fgStarted := time.Now().Add(-time.Minute)
	if err := savePersistedJob(jobsDir, PersistedJob{
		ID:        "fg-queued",
		Started:   fgStarted,
		Command:   "echo forgotten",
		Cwd:       root,
		OutputID:  outID,
		Status:    JobDone,
		Delivered: false,
	}); err != nil {
		t.Fatal(err)
	}

	var failSync atomic.Bool
	origSync := syncJobsRootDirFn
	syncJobsRootDirFn = func(r *os.Root) error {
		if failSync.Load() {
			return errors.New("injected dir sync failure")
		}
		return origSync(r)
	}
	t.Cleanup(func() { syncJobsRootDirFn = origSync })

	unblockCallback := make(chan struct{})
	callbackEntered := make(chan struct{})
	var closeUnblockOnce sync.Once
	var enterOnce sync.Once
	releaseCallback := func() {
		closeUnblockOnce.Do(func() { close(unblockCallback) })
	}
	t.Cleanup(releaseCallback)

	e := &Executor{
		Root:      root,
		OutputDir: outDir,
		OutputID:  outID,
		JobsDir:   jobsDir,
		Audit: func(entry AuditEntry) {
			if entry.Kind == "job_persist_error" {
				enterOnce.Do(func() { close(callbackEntered) })
				<-unblockCallback
			}
		},
		OnNotice: func(n JobNotice) {
			enterOnce.Do(func() { close(callbackEntered) })
			<-unblockCallback
		},
	}
	e.SwitchSession(outID)
	e.queuePendingDelete(pendingJobDelete{
		jobsDir:   jobsDir,
		id:        "fg-queued",
		started:   fgStarted,
		sessionID: outID,
		audit:     e.Audit,
	})
	failSync.Store(true)

	// RecoverSessionJobs must return immediately without starting a blocking
	// delete retry or invoking callbacks, while still excluding fg-queued.
	done := make(chan struct{})
	var recovered []RecoveredJob
	var recErr error
	go func() {
		defer close(done)
		recovered, recErr = e.RecoverSessionJobs(outID, nil, nil, nil)
	}()

	select {
	case <-done:
	case <-callbackEntered:
		releaseCallback()
		<-done
		t.Fatal("RecoverSessionJobs triggered a delete-retry callback synchronously")
	case <-time.After(3 * time.Second):
		releaseCallback()
		<-done
		t.Fatal("RecoverSessionJobs stalled on queued delete retry")
	}
	if recErr != nil {
		t.Fatalf("RecoverSessionJobs: %v", recErr)
	}
	if len(recovered) != 0 {
		t.Fatalf("expected queued pending delete to be excluded from recovery, got %+v", recovered)
	}

	failSync.Store(false)
	releaseCallback()
	if err := e.CloseJobs(context.Background()); err != nil {
		t.Fatalf("CloseJobs: %v", err)
	}
}

func TestPersistSwitchSessionAndRecoveryFinalizationDoNotStallOnDeleteCallback(t *testing.T) {
	saveQueuedAndRecoverable := func(t *testing.T, root, jobsDir, outID string, started time.Time) {
		t.Helper()
		if err := savePersistedJob(jobsDir, PersistedJob{
			ID:        "fg-queued",
			Started:   started,
			Command:   "echo forgotten",
			Cwd:       root,
			OutputID:  outID,
			Status:    JobDone,
			Delivered: false,
		}); err != nil {
			t.Fatal(err)
		}
		if err := savePersistedJob(jobsDir, PersistedJob{
			ID:             "bg-cleanup",
			Started:        started.Add(time.Second),
			Command:        "echo recoverable",
			Cwd:            root,
			OutputID:       outID,
			PID:            os.Getpid(),
			PGID:           1,
			ProcessStarted: "mismatched-recovery-test-token",
			Status:         JobRunning,
			GroupProof: &PersistedGroupProof{
				VerifiedAt:     started.Add(-time.Second),
				CleanupPending: true,
			},
		}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("direct_recovery_finalization", func(t *testing.T) {
		root := t.TempDir()
		sessionBase := t.TempDir()
		outID := "sess-recover-finalize-idle"
		outDir := filepath.Join(sessionBase, outID, "bash-output")
		jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
		started := time.Now().Add(-time.Minute)
		saveQueuedAndRecoverable(t, root, jobsDir, outID, started)

		unblockCallback := make(chan struct{})
		callbackEntered := make(chan struct{})
		var releaseOnce, enterOnce sync.Once
		releaseCallback := func() { releaseOnce.Do(func() { close(unblockCallback) }) }
		t.Cleanup(releaseCallback)

		e := &Executor{
			Root:      root,
			OutputDir: outDir,
			OutputID:  outID,
			JobsDir:   jobsDir,
			stopAdoptedGroupAfterExit: func(processGroupProof) error {
				return nil
			},
			Audit: func(entry AuditEntry) {
				if entry.Args == "fg-queued" && strings.Contains(entry.Error, "remove") {
					enterOnce.Do(func() { close(callbackEntered) })
					<-unblockCallback
				}
			},
			OnNotice: func(n JobNotice) {
				if n.JobID == "fg-queued" && strings.Contains(n.Message, "remove") {
					enterOnce.Do(func() { close(callbackEntered) })
					<-unblockCallback
				}
			},
		}
		e.SwitchSession(outID)
		e.queuePendingDelete(pendingJobDelete{
			jobsDir:   jobsDir,
			id:        "fg-queued",
			started:   started,
			sessionID: outID,
			audit:     e.Audit,
		})

		done := make(chan struct{})
		var recovered []RecoveredJob
		var recErr error
		go func() {
			defer close(done)
			recovered, recErr = e.RecoverSessionJobs(outID, nil, nil, nil)
		}()

		select {
		case <-done:
		case <-callbackEntered:
			releaseCallback()
			<-done
			t.Fatal("recovery finalization triggered queued delete-retry callback")
		case <-time.After(3 * time.Second):
			releaseCallback()
			<-done
			t.Fatal("RecoverSessionJobs stalled on queued delete during finalization")
		}
		if recErr != nil {
			t.Fatalf("RecoverSessionJobs: %v", recErr)
		}
		if len(recovered) != 1 || recovered[0].ID != "bg-cleanup" || recovered[0].Status != JobDone {
			t.Fatalf("expected only finalized bg-cleanup, got %+v", recovered)
		}
		releaseCallback()
		if err := e.CloseJobs(context.Background()); err != nil {
			t.Fatalf("CloseJobs: %v", err)
		}
	})

	t.Run("switch_session_then_recover_finalization", func(t *testing.T) {
		root := t.TempDir()
		sessionBase := t.TempDir()
		outID := "sess-switch-recover-finalize"
		outDir := filepath.Join(sessionBase, outID, "bash-output")
		jobsDir := filepath.Join(sessionBase, outID, "bash-output-jobs")
		started := time.Now().Add(-time.Minute)
		saveQueuedAndRecoverable(t, root, jobsDir, outID, started)

		var failSync atomic.Bool
		origSync := syncJobsRootDirFn
		syncJobsRootDirFn = func(r *os.Root) error {
			if failSync.Load() {
				return errors.New("injected dir sync failure")
			}
			return origSync(r)
		}
		t.Cleanup(func() { syncJobsRootDirFn = origSync })

		unblockCallback := make(chan struct{})
		callbackEntered := make(chan struct{})
		var releaseOnce, enterOnce sync.Once
		releaseCallback := func() { releaseOnce.Do(func() { close(unblockCallback) }) }
		t.Cleanup(releaseCallback)

		e := &Executor{
			Root:      root,
			OutputDir: outDir,
			OutputID:  outID,
			JobsDir:   jobsDir,
			stopAdoptedGroupAfterExit: func(processGroupProof) error {
				return nil
			},
			Audit: func(entry AuditEntry) {
				if entry.Args == "fg-queued" && strings.Contains(entry.Error, "remove") {
					enterOnce.Do(func() { close(callbackEntered) })
					<-unblockCallback
				}
			},
			OnNotice: func(n JobNotice) {
				if n.JobID == "fg-queued" && strings.Contains(n.Message, "remove") {
					enterOnce.Do(func() { close(callbackEntered) })
					<-unblockCallback
				}
			},
		}
		e.queuePendingDelete(pendingJobDelete{
			jobsDir:   jobsDir,
			id:        "fg-queued",
			started:   started,
			sessionID: "sess-old",
			audit:     e.Audit,
		})
		failSync.Store(true)

		switchDone := make(chan struct{})
		go func() {
			defer close(switchDone)
			e.SwitchSession(outID)
		}()
		select {
		case <-switchDone:
		case <-time.After(3 * time.Second):
			releaseCallback()
			<-switchDone
			t.Fatal("SwitchSession blocked on delete-retry callback")
		}
		select {
		case <-callbackEntered:
		case <-time.After(3 * time.Second):
			releaseCallback()
			t.Fatal("timed out waiting for async delete retry callback")
		}

		// Allow bg-cleanup's finalized record save to succeed while fg-queued's
		// remove callback remains blocked.
		failSync.Store(false)
		recDone := make(chan struct{})
		var recovered []RecoveredJob
		var recErr error
		go func() {
			defer close(recDone)
			recovered, recErr = e.RecoverSessionJobs(outID, nil, nil, nil)
		}()
		select {
		case <-recDone:
		case <-time.After(3 * time.Second):
			releaseCallback()
			<-recDone
			t.Fatal("RecoverSessionJobs blocked while delete-retry callback held")
		}
		if recErr != nil {
			t.Fatalf("RecoverSessionJobs: %v", recErr)
		}
		if len(recovered) != 1 || recovered[0].ID != "bg-cleanup" || recovered[0].Status != JobDone {
			t.Fatalf("expected only finalized bg-cleanup while fg-queued delete active, got %+v", recovered)
		}

		releaseCallback()
		if err := e.CloseJobs(context.Background()); err != nil {
			t.Fatalf("CloseJobs: %v", err)
		}
	})
}

var _ = errors.New
