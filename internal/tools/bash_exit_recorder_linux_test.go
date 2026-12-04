package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestReadBashExitCodeRejectsUntrustedEvidence(t *testing.T) {
	job := PersistedJob{
		ID: "bg-1", Started: time.Now(), JobToken: "job-token",
		PID: 111, PGID: 111, ProcessStarted: "boot-id:1000",
	}
	code := 0
	valid := bashExitRecord{
		Identity: ProcessIdentityInfo{PID: job.PID, PGID: job.PGID, StartToken: job.ProcessStarted},
		JobToken: job.JobToken, ExitCode: &code,
	}
	for _, kind := range []string{"valid", "missing", "legacy", "wrong_job", "reused_pid", "missing_code", "out_of_range", "partial", "symlink", "fifo"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, bashExitRecordName(job.ID, job.Started))
			record, witness := job, valid
			switch kind {
			case "legacy":
				record.JobToken = ""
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
			data, err := json.Marshal(witness)
			if err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "missing":
			case "fifo":
				if err := unix.Mkfifo(path, 0600); err != nil {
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
			if got, known := readBashExitCode(dir, record); known != (kind == "valid") || (known && got != code) {
				t.Fatalf("readBashExitCode = (%d, %t) for %s", got, known, kind)
			}
		})
	}
}
