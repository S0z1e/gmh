package tools

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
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

type signedBashExitRecord struct {
	Record    json.RawMessage `json:"record"`
	Signature []byte          `json:"signature"`
}

func openBashExitRecord(jobsDir, id string, started time.Time, create bool) (*os.File, error) {
	dirFD, err := unix.Open(jobsDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(dirFD)
	var info unix.Stat_t
	if err := unix.Fstat(dirFD, &info); err != nil {
		return nil, err
	}
	if info.Uid != uint32(os.Geteuid()) || info.Mode&0022 != 0 {
		return nil, os.ErrPermission
	}
	name := bashExitRecordName(id, started)
	flags := unix.O_PATH
	if create {
		flags = unix.O_WRONLY | unix.O_CREAT | unix.O_EXCL
	}
	fd, err := unix.Openat(dirFD, name, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	if create {
		return os.NewFile(uintptr(fd), name), nil
	}
	// Pin the inode without opening it for I/O. Special files can fail at open
	// or block, even though their contents could never be a valid exit record.
	defer unix.Close(fd)
	if err := unix.Fstat(fd, &info); err != nil {
		return nil, err
	}
	if info.Mode&unix.S_IFMT != unix.S_IFREG || info.Mode&0777 != 0600 {
		return nil, os.ErrPermission
	}
	return os.Open("/proc/self/fd/" + strconv.Itoa(fd))
}

func bashOutputPipeTargets(reader *os.File) []string {
	link, err := os.Readlink("/proc/self/fd/" + strconv.FormatUint(uint64(reader.Fd()), 10))
	if err == nil && strings.HasPrefix(link, "pipe:[") {
		return []string{link}
	}
	return nil
}

// The recorder becomes the job's session leader and remains Bash's parent
// when the harness dies. Only it inherits the write descriptor. The existing
// process-group cancellation and post-exit cleanup still cover the command.
func prepareBashExitRecorder(cmd *exec.Cmd, job *Job) (*bashExitRecorder, error) {
	if !job.persistedOnDisk || cmd.Err != nil {
		return nil, nil
	}
	if _, err := os.Stat("/proc/self/exe"); err != nil {
		return nil, err
	}
	f, err := openBashExitRecord(job.jobsDir, job.ID, job.Started, true)
	if err != nil {
		return nil, err
	}
	readyR, readyW, err := os.Pipe()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	launchR, launchW, err := os.Pipe()
	if err != nil {
		_ = f.Close()
		_ = readyR.Close()
		_ = readyW.Close()
		return nil, err
	}
	recorder := &bashExitRecorder{ready: readyR, launch: launchW, childFiles: []*os.File{f, readyW, launchR}, env: cmd.Env}
	fd := strconv.Itoa(3 + len(cmd.ExtraFiles))
	cmd.ExtraFiles = append(cmd.ExtraFiles, recorder.childFiles...)
	cmd.Args = append([]string{cmd.Path, bashExitRecorderArg, fd, cmd.Path}, cmd.Args...)
	cmd.Path = "/proc/self/exe"
	cmd.Env = []string{jobTokenEnvVar + "=" + job.JobToken}
	return recorder, nil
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
	unix.CloseOnExec(fd + 1)
	ready := os.NewFile(uintptr(fd+1), "recorder ready pipe")
	defer ready.Close()
	unix.CloseOnExec(fd + 2)
	launch := os.NewFile(uintptr(fd+2), "recorder launch pipe")
	defer launch.Close()
	// Unprivileged same-UID commands cannot read the signing key through
	// ptrace or /proc. Recovery pins its public key in job metadata.
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		return 125
	}
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return 125
	}
	if _, err := ready.Write(publicKey); err != nil {
		return 125
	}
	var env []string
	if err := json.NewDecoder(launch).Decode(&env); err != nil || env == nil {
		return 125
	}

	cmd := &exec.Cmd{
		Path: args[1], Args: args[2:], Env: env,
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
		data, _ := json.Marshal(bashExitRecord{Identity: id, JobToken: token, ExitCode: &code})
		signed := signedBashExitRecord{Record: data, Signature: ed25519.Sign(privateKey, data)}
		if err := json.NewEncoder(resultFile).Encode(signed); err == nil {
			_ = resultFile.Sync()
		}
	}
	return code
}

func readBashExitCode(jobsDir string, rec PersistedJob) (int, bool, error) {
	id := ProcessIdentityInfo{PID: rec.PID, PGID: rec.PGID, StartToken: rec.ProcessStarted}
	if jobsDir == "" || rec.JobToken == "" || !id.Valid() || len(rec.ExitRecordKey) != ed25519.PublicKeySize {
		return -1, false, nil
	}
	const maxExitRecordBytes = 1024
	f, err := openBashExitRecord(jobsDir, rec.ID, rec.Started, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			return -1, false, nil
		}
		return -1, false, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxExitRecordBytes+1))
	var signed signedBashExitRecord
	if err != nil {
		return -1, false, err
	}
	if len(data) > maxExitRecordBytes || json.Unmarshal(data, &signed) != nil ||
		!ed25519.Verify(ed25519.PublicKey(rec.ExitRecordKey), signed.Record, signed.Signature) {
		return -1, false, nil
	}
	var result bashExitRecord
	if json.Unmarshal(signed.Record, &result) != nil ||
		result.Identity != id || result.JobToken != rec.JobToken || result.ExitCode == nil ||
		*result.ExitCode < 0 || *result.ExitCode > 255 {
		return -1, false, nil
	}
	return *result.ExitCode, true, nil
}
