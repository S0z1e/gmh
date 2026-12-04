package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"minimalharness/internal/checkpoint"
	"minimalharness/internal/session"
	"minimalharness/internal/tools"
)

func TestLinuxCrashRecoveryDeliversExitCodeOnce(t *testing.T) {
	for _, timing := range []string{"during_downtime", "after_adoption"} {
		for _, code := range []int{0, 3} {
			t.Run(fmt.Sprintf("%s/exit_%d", timing, code), func(t *testing.T) {
				t.Setenv("HOME", t.TempDir())
				root := t.TempDir()
				release := filepath.Join(root, "release")
				executions := filepath.Join(root, "executions")
				command := fmt.Sprintf("echo ran >> %q; echo READY; for ((i=0; i<500; i++)); do [ ! -f %q ] || exit %d; sleep 0.02; done; exit 124", executions, release, code)
				meta := runAgentCrashHelper(t, root, command, "READY")
				releaseJob := func() {
					t.Helper()
					if err := os.WriteFile(release, nil, 0600); err != nil {
						t.Fatal(err)
					}
				}
				if timing == "during_downtime" {
					releaseJob()
					deadline := time.Now().Add(5 * time.Second)
					for {
						if _, _, alive := tools.ProcessIdentity(meta.PID); !alive {
							break
						}
						if time.Now().After(deadline) {
							t.Fatal("job did not exit while harness was down")
						}
						time.Sleep(20 * time.Millisecond)
					}
				}

				resume := func() (*session.Store, *tools.Executor) {
					t.Helper()
					store, err := session.Open(meta.SessionID, session.OpenOptions{Workspace: root, Existing: true})
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = store.Close() })
					exec := &tools.Executor{Root: root, OutputDir: store.OutputDir(), OutputID: store.OutputID(), JobsDir: store.JobsDir()}
					exec.SwitchSession(store.ID)
					t.Cleanup(func() { _ = exec.CloseJobs(context.Background()) })
					history, err := session.Load(store.ID)
					if err != nil {
						t.Fatal(err)
					}
					if recovered, err := RecoverExecutorJobs(exec, store.ID, history); err != nil || len(recovered) != 1 {
						t.Fatalf("recovered = %+v, err = %v", recovered, err)
					}
					return store, exec
				}
				checkExit := func(job *tools.Job) {
					t.Helper()
					res, ok := job.Result()
					if !ok || res.ExitCodeUnknown || res.ExitCode != code || (res.Err != nil) != (code != 0) {
						t.Fatalf("result = %+v, ok = %t, want known exit %d", res, ok, code)
					}
				}
				store, exec := resume()
				job := exec.Jobs()[0]
				if timing == "after_adoption" {
					if snap := job.Snapshot(); snap.Status != tools.JobRunning || !snap.Adopted {
						t.Fatalf("expected live adoption before release, got %+v", snap)
					}
					releaseJob()
				}
				select {
				case <-job.Done():
				case <-time.After(5 * time.Second):
					t.Fatal("resumed job did not finish")
				}
				checkExit(job)
				messages, err := SaveJobResultsMessages(store, exec.Jobs())
				if err != nil || len(messages) != 1 {
					t.Fatalf("completion messages = %+v, err = %v", messages, err)
				}
				message := messages[0]
				if !strings.Contains(message.Content, fmt.Sprintf("exit %d", code)) || message.Observation == nil || len(message.Observation.Jobs) != 1 {
					t.Fatalf("completion missing exit %d: %+v", code, message)
				}
				completion := message.Observation.Jobs[0]
				if completion.Status != checkpoint.Done || completion.ExitCode == nil || *completion.ExitCode != code {
					t.Fatalf("structured completion = %+v, want exit %d", completion, code)
				}
				if err := exec.CloseJobs(t.Context()); err != nil {
					t.Fatal(err)
				}
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
				store, exec = resume()
				checkExit(exec.Jobs()[0])
				if messages, err := SaveJobResultsMessages(store, exec.Jobs()); err != nil || len(messages) != 0 {
					t.Fatalf("second resume delivered %+v, err = %v", messages, err)
				}
				if data, err := os.ReadFile(executions); err != nil || string(data) != "ran\n" {
					t.Fatalf("command executions = %q, err = %v, want one", data, err)
				}
			})
		}
	}
}
