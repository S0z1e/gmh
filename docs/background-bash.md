# Background bash (long commands don't block the loop)

A bash call that runs longer than the background threshold (default
120s, `-bg-threshold` / `OPENAI_BG_THRESHOLD_SECONDS`; `0` disables
it) keeps running as a job instead of blocking the model: the model
gets a "still running in the background (job bg-1)" observation and
continues with other work. When the model stops calling tools, the
loop waits for the running jobs and feeds each result back as a user
message ("Background job bg-1 finished (exit 0). Output: …"), so the
model can act on it. The result is a user message, not a second tool
message for the same call id — the call already has its tool result,
and a second one with the same id is a 400 from the API. A bash call
that finishes within the threshold never becomes a job. `/jobs` lists
the background jobs (id, status, elapsed, command, exit code once
done). The denylist, timeout, 64 KiB output cap and audit log apply
to background jobs exactly as to synchronous ones. `-p` print mode
never backgrounds (it stays synchronous). If the step cap hits (or
the API call fails) with jobs still running, their results are still
delivered to the session before the error is reported, capped at
32 KiB head+tail. Quitting (`/quit`, `/exit`, RPC `quit`, or orderly
shutdown) stops running and adopted jobs across the current and retained
sessions and saves their results before releasing session writer locks.

Explicit `background:true` jobs run with a 2-hour default max lifetime
(`DefaultBackgroundMaxLifetime`, 7200s) unless a per-call `timeout` (up
to 600s) is passed. Override the lifetime cap via `-bg-max-lifetime`,
`OPENAI_BACKGROUND_MAX_LIFETIME_SECONDS`, or `backgroundMaxLifetimeSeconds`
in config (`0` disables the cap).

Foreground commands follow turn cancellation until handed to the session as
background jobs. Normal turn cleanup or turn cancellation preserves
session-owned jobs, whereas an explicit abort (RPC `abort`) cancels
background jobs belonging to the active session. Each session has a separate
registry, so starting or resuming another session cannot inject the previous
session's results.

After a harness crash or restart, reopening a session validates each persisted
job's OS process identity (`PID`, process group, and OS start token): verifiable
live processes are adopted (with notice that post-crash stdout/stderr pipe
capture closed on crash while pre-crash output stays readable). Recovery never
replays a command. It refuses to signal reused PIDs and marks jobs `unknown`
when neither a live process nor reliable completion evidence is available. If a job's leader
exited while pending post-exit cleanup or while verified descendants remain alive
(including across multiple restarts), recovery revalidates the persisted group
proof, cleans up remaining verified descendants and finishes the job `done` (with
a recovery note and `ExitCodeUnknown: true` when exit status was unavailable),
or retains it as `running` and stoppable via `/jobs stop <id>` if cleanup fails
transiently (marking it `unknown` only on identity mismatch). Adopted jobs retain
their persisted absolute deadline (records written without one fall back to
`Started` + 2 hours): remaining time is enforced on adoption, deadlines that
expired while the harness was down stop the verified process group immediately
on adoption with a recovery note, remaining verified descendants are cleaned up
when an adopted leader exits across macOS, Linux, and Windows (using process
groups/`pidfd` and inherited descriptors on Unix, and process-tree snapshots with
parent ancestry and creation-time handle revalidation on Windows), and wait
errors keep the job stoppable. On Linux, a recorder in the job's process group
waits for Bash and signs its numeric exit code with the job token and OS process
identity. Bash starts after the harness has saved the recorder's identity and
public key in the job record. The recorder keeps the private key out of the
command's environment and disables unprivileged process inspection. Recovery
trusts the session's job metadata, like the rest of the persisted session. An
unsandboxed command that can rewrite the job metadata itself shares that trust
boundary, so use sandbox mode for untrusted commands.

Recovery verifies the signed result for jobs that finished during downtime or
after live adoption. The recovered code is saved with the job and delivered
through the usual completion message. Legacy jobs, signal deaths, and jobs with
missing or invalid evidence still report that the exit status is unavailable.
In bubblewrap, foreground commands keep their harness-bound lifetime. Explicit
background commands keep the recorder as bubblewrap's parent across a crash.
Startup
and `/jobs` also surface orphaned running jobs from other unsupervised sessions
in the same workspace, naming the session to resume. `/jobs stop <id>` (and
`/jobs kill <id>`) explicitly stops a running or adopted job and refuses
`unknown` jobs safely.
