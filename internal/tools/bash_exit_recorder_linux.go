package tools

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const bashExitRecorderArg = "--gmh-internal-bash-exit-recorder"

type bashExitRecord struct {
	Identity ProcessIdentityInfo `json:"process"`
	JobToken string              `json:"job_token"`
	ExitCode *int                `json:"exit_code"`
}

func openBashExitRecord(jobsDir, id string, started time.Time, flags int) (*os.File, error) {
	dirFD, err := unix.Open(jobsDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(dirFD)
	name := bashExitRecordName(id, started)
	fd, err := unix.Openat(dirFD, name, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

// The recorder becomes the job's session leader and remains Bash's parent
// when the harness dies. Only it inherits the write descriptor. The existing
// process-group cancellation and post-exit cleanup still cover the command.
func prepareBashExitRecorder(cmd *exec.Cmd, job *Job) *os.File {
	if job.jobsDir == "" || cmd.Err != nil {
		return nil
	}
	if _, err := os.Stat("/proc/self/exe"); err != nil {
		return nil
	}
	f, err := openBashExitRecord(job.jobsDir, job.ID, job.Started, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL)
	if err != nil {
		return nil
	}
	fd := strconv.Itoa(3 + len(cmd.ExtraFiles))
	cmd.ExtraFiles = append(cmd.ExtraFiles, f)
	cmd.Args = append([]string{cmd.Path, bashExitRecorderArg, fd, cmd.Path}, cmd.Args...)
	cmd.Path = "/proc/self/exe"
	return f
}

func init() {
	// Re-exec works for every binary using Executor, including test helpers.
	if len(os.Args) > 1 && os.Args[1] == bashExitRecorderArg {
		// The recorder has closed its own files. Exit directly so process-wide
		// hooks (including the race runtime's exit sleep) cannot delay JobDone.
		unix.Exit(runBashExitRecorder(os.Args[2:]))
	}
}

func runBashExitRecorder(args []string) int {
	if len(args) < 3 {
		return 125
	}
	fd, err := strconv.Atoi(args[0])
	if err != nil || fd < 3 || fd > 4 {
		return 125
	}
	unix.CloseOnExec(fd)
	resultFile := os.NewFile(uintptr(fd), "job exit record")
	defer resultFile.Close()

	cmd := &exec.Cmd{
		Path: args[1], Args: args[2:], Env: os.Environ(),
		Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr,
	}
	if fd == 4 {
		script := os.NewFile(3, "bash script")
		defer script.Close()
		cmd.ExtraFiles = []*os.File{script}
	}
	pid := os.Getpid()
	info := inspectProcess(pid)
	id := ProcessIdentityInfo{PID: pid, PGID: info.PGID, StartToken: info.StartToken}
	if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
		fmt.Fprintln(os.Stderr, err)
		return 126
	}
	status := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !status.Exited() {
		// Propagate a signal to the harness as a signal, without Go's runtime
		// signal handlers and without publishing a numeric exit code for it.
		sig := strconv.Itoa(int(status.Signal()))
		_ = unix.Exec("/bin/sh", []string{"sh", "-c", `kill -"$1" "$$"`, "sh", sig}, []string{})
		return 125
	}
	code := status.ExitStatus()
	if token := os.Getenv(jobTokenEnvVar); id.Valid() && token != "" {
		if err := json.NewEncoder(resultFile).Encode(bashExitRecord{Identity: id, JobToken: token, ExitCode: &code}); err == nil {
			_ = resultFile.Sync()
		}
	}
	return code
}

func readBashExitCode(jobsDir string, rec PersistedJob) (int, bool) {
	id := ProcessIdentityInfo{PID: rec.PID, PGID: rec.PGID, StartToken: rec.ProcessStarted}
	if jobsDir == "" || rec.JobToken == "" || !id.Valid() {
		return -1, false
	}
	const maxExitRecordBytes = 1024
	f, err := openBashExitRecord(jobsDir, rec.ID, rec.Started, unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return -1, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return -1, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxExitRecordBytes+1))
	var result bashExitRecord
	if err != nil || len(data) > maxExitRecordBytes || json.Unmarshal(data, &result) != nil ||
		result.Identity != id || result.JobToken != rec.JobToken || result.ExitCode == nil ||
		*result.ExitCode < 0 || *result.ExitCode > 255 {
		return -1, false
	}
	return *result.ExitCode, true
}
