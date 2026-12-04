package tools

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestReadBashExitCodeRejectsUntrustedEvidence(t *testing.T) {
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	job := PersistedJob{
		ID: "bg-1", Started: time.Now(), JobToken: "job-token",
		ExitRecordKey: publicKey,
		PID:           111, PGID: 111, ProcessStarted: "boot-id:1000",
	}
	code := 0
	valid := bashExitRecord{
		Identity: ProcessIdentityInfo{PID: job.PID, PGID: job.PGID, StartToken: job.ProcessStarted},
		JobToken: job.JobToken, ExitCode: &code,
	}
	for _, kind := range []string{"valid", "missing", "legacy", "wrong_job", "reused_pid", "missing_code", "out_of_range", "forged", "partial", "symlink", "fifo", "socket"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			if kind == "socket" {
				// sockaddr_un limits the pathname to 108 bytes.
				var err error
				dir, err = os.MkdirTemp("/tmp", "gmh-exit-")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.RemoveAll(dir) })
			}
			path := filepath.Join(dir, bashExitRecordName(job.ID, job.Started))
			record, witness := job, valid
			switch kind {
			case "legacy":
				record.ExitRecordKey = nil
			case "wrong_job":
				witness.JobToken = "other-token"
			case "reused_pid":
				witness.Identity.StartToken = "boot-id:9000"
			case "missing_code":
				witness.ExitCode = nil
			case "out_of_range":
				badCode := 256
				witness.ExitCode = &badCode
			}
			payload, err := json.Marshal(witness)
			if err != nil {
				t.Fatal(err)
			}
			signed := signedBashExitRecord{Record: payload, Signature: ed25519.Sign(privateKey, payload)}
			if kind == "forged" {
				changedCode := 3
				witness.ExitCode = &changedCode
				signed.Record, err = json.Marshal(witness)
				if err != nil {
					t.Fatal(err)
				}
			}
			data, err := json.Marshal(signed)
			if err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "missing":
			case "fifo":
				if err := unix.Mkfifo(path, 0600); err != nil {
					t.Fatal(err)
				}
			case "socket":
				fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer unix.Close(fd)
				if err := unix.Bind(fd, &unix.SockaddrUnix{Name: path}); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				target := filepath.Join(dir, "target")
				if err := os.WriteFile(target, data, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			default:
				if kind == "partial" {
					data = data[:len(data)-1]
				}
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if got, known, err := readBashExitCode(dir, record); err != nil || known != (kind == "valid") || (known && got != code) {
				t.Fatalf("readBashExitCode = (%d, %t, %v) for %s", got, known, err, kind)
			}
		})
	}
}

func TestLinuxCrashBeforeJobPublicationDoesNotRunBash(t *testing.T) {
	root, jobsDir := t.TempDir(), t.TempDir()
	marker := filepath.Join(root, "started")
	helper, _ := spawnCrashHelper(t, map[string]string{
		"GMH_HELPER_ROOT": root, "GMH_HELPER_JOBSDIR": jobsDir,
		"GMH_HELPER_OUTID": "before-publish", "GMH_HELPER_BEFORE_PUBLISH": "1",
		"GMH_HELPER_CMD": fmt.Sprintf("echo ran > %q; exit 3", marker),
	})
	// The real recorder has started and must wait for the running record.
	time.Sleep(150 * time.Millisecond)
	if err := helper.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helper.Wait()
	e := &Executor{Root: root, JobsDir: jobsDir}
	t.Cleanup(func() { _ = e.CloseJobs(context.Background()) })
	res, err := e.RecoverSessionJobs("before-publish", nil, nil, nil)
	if err != nil || len(res) != 1 || res[0].Status != JobUnknown || res[0].ExitCode != nil {
		t.Fatalf("interrupted launch recovery = %+v, %v", res, err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("command should never have launched, marker stat = %v", err)
	}
}

func TestLinuxSandboxCrashRecorderLifetime(t *testing.T) {
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skip("bwrap is unavailable")
	}
	if err := ProbeSandbox(bwrap); err != nil {
		t.Skipf("bubblewrap namespaces are unavailable: %v", err)
	}
	for _, mode := range []string{"foreground", "background"} {
		t.Run(mode, func(t *testing.T) {
			root, jobsDir, outDir := t.TempDir(), t.TempDir(), t.TempDir()
			release := filepath.Join(root, "release")
			cmd := fmt.Sprintf("echo READY; for ((i=0; i<200; i++)); do [ ! -f %q ] || exit 3; sleep 0.025; done", release)
			env := map[string]string{
				"GMH_HELPER_ROOT": root, "GMH_HELPER_JOBSDIR": jobsDir, "GMH_HELPER_OUTDIR": outDir,
				"GMH_HELPER_OUTID": mode, "GMH_HELPER_BWRAP": bwrap, "GMH_HELPER_CMD": cmd, "GMH_HELPER_WAIT_TEXT": "READY",
			}
			if mode == "foreground" {
				env["GMH_HELPER_FOREGROUND"] = "1"
			}
			helper, meta := spawnCrashHelper(t, env)
			if data, err := os.ReadFile(meta.OutputFile); err != nil || !strings.Contains(string(data), "READY") {
				t.Fatalf("sandbox never started, output = %q, err = %v", data, err)
			}
			if err := helper.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			_ = helper.Wait()
			if mode == "background" {
				if _, _, alive := ProcessIdentity(meta.PID); !alive {
					t.Fatal("sandboxed background job did not survive the harness crash")
				}
				if err := os.WriteFile(release, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			for deadline := time.Now().Add(3 * time.Second); inspectProcess(meta.PID).Alive; {
				if time.Now().After(deadline) {
					t.Fatal("sandbox process did not exit")
				}
				time.Sleep(20 * time.Millisecond)
			}
			e := &Executor{Root: root, JobsDir: jobsDir}
			res, err := e.RecoverSessionJobs(mode, nil, nil, nil)
			if err != nil || len(res) != 1 {
				t.Fatalf("recovery = %+v, %v", res, err)
			}
			if mode == "foreground" && res[0].ExitCode != nil {
				t.Fatalf("sandboxed foreground job survived long enough to record completion: %+v", res[0])
			}
			if mode == "background" && (res[0].ExitCode == nil || *res[0].ExitCode != 3) {
				t.Fatalf("sandboxed background job lost its exit code: %+v", res[0])
			}
		})
	}
}

func TestLinuxPostExitCleanupUsesKnownChildWhenLeaderIdentityChanges(t *testing.T) {
	childFile := filepath.Join(t.TempDir(), "child")
	cmd := exec.CommandContext(t.Context(), "bash", "-c", fmt.Sprintf("sleep 30 & echo $! > %q; wait; exec sleep 30", childFile))
	configureProcess(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = killProcessTree(cmd)
		_ = cmd.Wait()
	})
	var child int
	for deadline := time.Now().Add(3 * time.Second); child <= 0; {
		data, _ := os.ReadFile(childFile)
		child, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		if time.Now().After(deadline) {
			t.Fatal("child PID was not published")
		}
		time.Sleep(10 * time.Millisecond)
	}
	info := inspectProcess(child)
	proof := processGroupProof{
		Leader:       ProcessIdentityInfo{PID: cmd.Process.Pid, PGID: info.PGID, StartToken: "1"},
		KnownMembers: map[int]string{child: info.StartToken},
		UID:          info.UID, HasUID: info.HasUID, SID: info.SID,
		ExitRecorded: true,
	}
	// The actual leader has a different token. Only the known child may be stopped.
	if err := stopAdoptedProcessGroupAfterExitTrack(&proof); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Fatal(err)
	}
	if inspectProcess(child).Alive || !inspectProcess(cmd.Process.Pid).Alive {
		t.Fatal("expected the verified child to be stopped and the mismatched leader to survive")
	}
	if err := stopAdoptedProcessGroupAfterExitTrack(&proof); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("verified empty cleanup still failed: %v", err)
	}
}

func writeSignedExit(t *testing.T, jobsDir string, job *PersistedJob, code int) {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	job.ExitRecordKey = publicKey
	payload, err := json.Marshal(bashExitRecord{
		Identity: ProcessIdentityInfo{PID: job.PID, PGID: job.PGID, StartToken: job.ProcessStarted},
		JobToken: job.JobToken, ExitCode: &code,
	})
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(signedBashExitRecord{Record: payload, Signature: ed25519.Sign(privateKey, payload)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobsDir, bashExitRecordName(job.ID, job.Started)), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestLinuxRecoveryPrefersRecordedExitOverExpiredDeadline(t *testing.T) {
	jobsDir := t.TempDir()
	pid, pgid, start := spawnLiveSleepGroup(t, "exec sleep 30")
	job := PersistedJob{
		ID: "bg-1", Started: time.Now().Add(-time.Minute), Deadline: time.Now().Add(-time.Second),
		Status: JobRunning, PID: pid, PGID: pgid, ProcessStarted: start, JobToken: "deadline-test",
	}
	// A live leader stands in for a recorder that has written the result and
	// has yet to exit. Restart occurs after the job deadline.
	code := 3
	writeSignedExit(t, jobsDir, &job, code)
	if err := savePersistedJob(jobsDir, job); err != nil {
		t.Fatal(err)
	}
	e := &Executor{Root: t.TempDir(), JobsDir: jobsDir}
	t.Cleanup(func() { _ = e.CloseJobs(context.Background()) })
	recovered, err := e.RecoverSessionJobs("expired-deadline", nil, nil, nil)
	if err != nil || len(recovered) != 1 || recovered[0].Status != JobDone || recovered[0].ExitCode == nil || *recovered[0].ExitCode != code {
		t.Fatalf("recovered = %+v, err = %v, want recorded exit 3", recovered, err)
	}
}

func TestLinuxCloseJobsPreservesPublishedExit(t *testing.T) {
	jobsDir := t.TempDir()
	pid, pgid, start := spawnLiveSleepGroup(t, "exec sleep 30")
	rec := PersistedJob{
		ID: "bg-1", Started: time.Now(), Unlimited: true,
		Status: JobRunning, PID: pid, PGID: pgid, ProcessStarted: start, JobToken: "close-test",
	}
	writeSignedExit(t, jobsDir, &rec, 3)
	if err := savePersistedJob(jobsDir, rec); err != nil {
		t.Fatal(err)
	}
	e := &Executor{Root: t.TempDir(), JobsDir: jobsDir}
	recovered, err := e.RecoverSessionJobs("close-test", nil, nil, nil)
	if err != nil || len(recovered) != 1 || recovered[0].Status != JobRunning {
		t.Fatalf("expected a live adopted job, got %+v, err = %v", recovered, err)
	}
	if err := e.CloseJobs(t.Context()); err != nil {
		t.Fatal(err)
	}
	records, err := loadPersistedJobs(jobsDir)
	if err != nil || len(records) != 1 || records[0].ExitCode == nil || *records[0].ExitCode != 3 {
		t.Fatalf("closed job lost published exit 3: %+v, err = %v", records, err)
	}
}

func TestLinuxRecorderSetupFailureDoesNotRunBash(t *testing.T) {
	jobsDir := t.TempDir()
	if err := os.Chmod(jobsDir, 0777); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	ex := &Executor{Root: root, JobsDir: jobsDir}
	job, err := ex.BashBackground(t.Context(), BashArgs{Command: "touch ran", Background: true})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-job.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("job did not report recorder setup failure")
	}
	res, ok := job.Result()
	if !ok || res.Err == nil || !strings.Contains(res.Err.Error(), "prepare Linux job exit recorder") {
		t.Fatalf("result = %+v, ok = %t, want recorder setup error", res, ok)
	}
	if _, err := os.Stat(filepath.Join(root, "ran")); !os.IsNotExist(err) {
		t.Fatalf("Bash should never have launched, marker stat = %v", err)
	}
}

func TestLinuxCompletionReadRetriesDescriptorExhaustion(t *testing.T) {
	jobsDir := t.TempDir()
	rec := PersistedJob{
		ID: "bg-1", Started: time.Now(), PID: 111, PGID: 111, ProcessStarted: "boot:1000", JobToken: "retry-test",
	}
	writeSignedExit(t, jobsDir, &rec, 3)
	job := &Job{
		ID: rec.ID, Started: rec.Started, jobsDir: jobsDir, PID: rec.PID, PGID: rec.PGID,
		ProcessStarted: rec.ProcessStarted, JobToken: rec.JobToken, exitRecordKey: rec.ExitRecordKey,
		done: make(chan struct{}),
	}
	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	if newLimit := (unix.Rlimit{Cur: min(256, limit.Cur), Max: limit.Max}); newLimit.Cur < limit.Cur {
		if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &newLimit); err != nil {
			t.Fatal(err)
		}
		defer unix.Setrlimit(unix.RLIMIT_NOFILE, &limit)
	}
	release := exhaustFDsUntilEMFILE(t)
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		code, known, err := job.waitRecordedBashExit(ctx, nil)
		if !known || code != 3 || err != nil {
			err = fmt.Errorf("completion read = (%d, %t, %v), want known exit 3", code, known, err)
		}
		result <- err
	}()
	for job.Snapshot().WaitError == "" {
		select {
		case err := <-result:
			t.Fatalf("completion settled before descriptor pressure was relieved: %v", err)
		case <-ctx.Done():
			t.Fatal("did not observe retryable completion read error")
		case <-time.After(10 * time.Millisecond):
		}
	}
	release()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}
