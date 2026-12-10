# Plugins (JavaScript, via moejs)

Plugins extend the agent with new tools written in JavaScript (or
TypeScript, types stripped). One directory per plugin under
`.agents/plugins/<name>/`, with a `plugin.json` and one entry file.
Project plugins load only after `--workspace-trust trust`; the saved decision
is reused on later runs. An untrusted workspace lists them as disabled and
does not execute their top-level code or hooks.

Example manifest:

```json
{"name": "todo", "description": "A personal todo list.", "version": "1.0.0", "entry": "todo.js"}
```

The entry registers tools at its top level through the `harness`
global; the model then sees them like the eight built-ins:

```js
harness.registerTool("todo_add", "Add a todo item.", {
  type: "object",
  properties: { text: { type: "string" } },
  required: ["text"],
}, (args) => {
  // ...return the observation as a string
});
```

Host API: `harness.registerTool(name, description, parameters,
handler)`; `harness.log(...)` (one line on stderr);
`harness.readFile(path)` / `harness.writeFile(path, content)` — a
file store jailed to the plugin's own data dir,
`.agents/plugins/<name>/data/` (paths must stay inside it;
`../escape` and absolute paths are refused, and plugins cannot see
each other's data). No bash, no network, no arbitrary filesystem in
Phase 1. Phase 3 adds commands, hooks and modes (below); Phase 4
adds the lifecycle hooks (also below).

A plugin tool runs JS only, inside its own runtime (16 MiB memory
limit, 10 s call timeout with interrupt — a timed-out or
memory-limited call leaves the runtime usable for the next call),
so it needs no approval in suggest mode. Cancelling a call that
stops within five seconds reuses that runtime and does not mark the
plugin broken. A call still running after those five seconds is
abandoned while it unwinds: user cancellation never marks the plugin
broken (if the call stops before the next call needs the runtime,
that runtime is reused; otherwise the next call rebuilds a fresh
runtime), while a timed-out call triggers an immediate rebuild. Only
a rebuild that actually installs counts toward the allowance of
three successful rebuilds per ten minutes. Compile, load,
registration, and load-timeout failures do not count against that
allowance, and instead back off exponentially (from one second up to
five minutes) so a broken entry cannot stall every tool call while
still recovering once fixed. Every rebuild wait has a bounded
deadline even when the caller has none, and temporary refusals
(rebuild in progress, failed-load backoff, unwinding wedged calls,
or exhausted rebuild window) report retryable errors rather than
permanent unavailability. At most four abandoned calls or stuck loads
may be unwinding at once, and that cap lifts as soon as one of them
finishes, even after the ten-minute window has elapsed.

At startup, plugin discovery has a **15-second total deadline**. Within
that budget, each enabled plugin gets up to five seconds to read its
manifest and entry, compile, and finish initialization. A per-plugin timeout
lets discovery continue in directory order. When the total deadline expires,
setup keeps the tools, commands, and hooks already loaded. It reports the
remaining enabled plugins as skipped, with their names and reasons on
stderr and in the plugin listing. Cancelling startup interrupts discovery
and returns the caller's cancellation error. In the CLI and TUI, Ctrl-C
cancels startup. A second Ctrl-C can terminate the process if setup is
still waiting on a synchronous read.

Up to four plugin initializations can run at once across setups in the same
process. A timed-out or cancelled initializer blocked in a host call keeps
its slot until it returns and its candidate is discarded. If all four slots
are occupied, discovery skips the next candidate and reports the limit.

Other load errors also skip the plugin with a warning on stderr. A missing
plugins directory loads nothing. Set `HARNESS_PLUGINS=0` (or `false`) to
disable plugin loading entirely.

Disable one plugin in the config file (global or project; a project
section replaces the global one):

```json
{"plugins": {"disabled": ["todo"]}}
```

A disabled plugin is skipped entirely at load — its entry is never
compiled, no runtime is created — and its tools never reach the
model. A disabled name that matches no plugin warns at load, so a
typo is visible. `/plugins` lists every discovered plugin with its
tools and state (`loaded` / `disabled` / `skipped` with the reason),
and RPC `list_plugins` returns the same information. There is no hot
reload and no enable/disable command: edit the config file and
restart. The harness never rewrites the config file.

## Commands

A plugin can register slash commands the user runs from the REPL
(or the GUI, via the RPC `command` request):

```js
harness.registerCommand("plan", "Switch to plan mode.", (args) => {
  // args is the raw text after "/plan", unparsed.
  return "Plan mode: read-only.";
});
```

Commands register at load time only (like tools: a handler that
registers one after load fails). The name must be lowercase
alphanumeric with underscores, and must not collide with a built-in
slash command (`image`, `sessions`, `plugins`, `resume`, `steal`, `rename`,
`model`, `quit`, `exit`, `usage`, `jobs`, `clear`, `compact`,
`skill`). The handler returns the output text (any other value is
JSON-encoded); a throw or a call past the 10 s timeout becomes
`[error]`. An unknown `/foo` is still a task for the model, not an
error.

## Hooks

A plugin can watch and gate tool calls (at most one handler per
event per plugin, registered at load time only):

```js
harness.on("tool_call", (input) => {
  // input: {tool, args}. Return undefined (or true) to allow,
  // {deny: "reason"} to deny, or {args: {...}} to rewrite the call.
});
harness.on("tool_result", (input) => {
  // input: {tool, args, result, error}. Return a string to replace
  // the observation the model sees, or undefined to keep it.
});
```

`tool_call` hooks run after the tool-start event and before the
approval prompt, in plugin load order; the first denial stops the
chain, and arg rewrites chain on. A denied call never prompts: the
model gets the observation `Denied by plugin <name>: <reason>` and a
tool-end event with an error, and the denial is audited like a
refused approval. A hook that throws or times out **denies the
call** (fail closed). `tool_result` hooks run after the tool
dispatches (including bash and ask_user) and
before the result enters history; a hook that throws, times out, or
returns a non-string keeps the original result and warns on stderr
(fail open). Hooks never bypass approval: anything they let through
still prompts in suggest mode.

A delegated investigation runs the parent's admitted `tool_call`, `tool_result` and `stop` hook programs in a fresh JavaScript runtime. A delegate that fails before that worker starts still runs the parent's `tool_result` hooks; the saved receipt keeps its status and reason. The worker uses the source loaded by the parent and checks those hook registrations before its first model request. JavaScript globals are local to that runtime. Hooks that need session-wide state can read it from the plugin's data directory using `harness.getSession()`.

## Lifecycle hooks

Six lifecycle hooks, all registered with `harness.on` at load time
only, at most one per event per plugin. Unlike `tool_call`, all
six **fail open**: a hook that throws, times out, or returns an
unusable value is skipped with a stderr warning and the turn,
compact, or session switch carries on without it.

`before_agent_start` — per-turn context injection. Runs once per
turn, before the model call, in plugin load order; the
contributions are concatenated into a `user` message with session kind
`turn_context`, appended after the current task and persisted. Each contribution
is prefixed `"[plugin <name>] "`. A new snapshot is appended every turn, including
when contributions are empty; earlier snapshots are historical state. This
keeps the system prefix stable across turns and preserves context on resume.
Snapshots describe task-start state; later tool results and compaction summaries
can update it. An explicit `context` hook still may rewrite the starting history.
The todo pilot uses it to inject
the open todos, so the model knows what is pending without calling
`todo_list` first.

```js
harness.on("before_agent_start", (input) => {
  // input: {session, mode}. Return a string to inject, or
  // undefined (or an empty string) for nothing.
  return "Open todos (2): #1 buy milk; #2 call mom";
});
```

`context` — rewrite the turn's starting messages. Runs once per
turn, before the current `before_agent_start` snapshot and the model call, in
load order (each hook sees the previous one's rewrite). The input
is `{session, mode, messages}` — the turn's starting history with
the system message excluded (the harness prepends its own system
prompt itself). Return the modified list, or undefined to keep the
current one. The rewrite is in-memory only: the session file
keeps the true history, so a rewrite never persists. The returned
list is validated (an array of messages with roles `user`,
`assistant` or `tool` — a `system` message is rejected, since the
harness owns the system prompt); an invalid return keeps the
original. Image bytes never travel as JSON, so images in a
rewritten list are restored from the original history by path —
a hook cannot inject image bytes it never had.

`session_before_compact` — extra instructions for the summary.
Runs when a session is compacted (manual `/compact` and
auto-compact share the one insertion point), in load order; the
instructions are appended to the compact prompt after section 6
and before the conversation, each prefixed `"[plugin <name>] "`.
The plan pilot uses it to ask the summary to keep the current
plan. It is append-only: a plugin steers what the summary keeps,
it cannot replace the summary.

```js
harness.on("session_before_compact", (input) => {
  // input: {session, messages: count} — the count, not the list.
  return 'Keep the current plan in the summary — title: "Demo".';
});
```

`session_start` / `session_switch` — notifications when a session
becomes current through `NewSession`, `LoadSession` or `ResumeSession`.
RPC `new_session` fires `session_start` with `{session}` for the new
session, then `session_switch` with `{session, previous}`. Loading a
session also fires `session_start`, and fires `session_switch` only when
the id changes. Plugins load after the initial session is created.
Startup, `/clear`, RPC `clear` and `ResetSession` fire neither hook.
The harness ignores return values and reports hook failures as warnings.

`stop` — turn-end gate (Claude Code's Stop hook). Runs when the
model would otherwise end the turn, in load order, with
`{session, lastText}` — the final answer it is about to give.
Return a non-empty string to veto the end (the reason is fed back
to the model as a user message — `"A stop hook blocked the turn
from ending: <reason>. Address it before finishing, then answer
again."` — and the turn continues); return undefined or an empty
string to let it end. The first veto stops the chain. A hook that
throws, times out, or returns a non-string is skipped with a
warning (fail open — a broken check must not trap a turn). After
8 consecutive vetoes the turn is allowed to end anyway, so a
never-passing check cannot loop forever. The RPC, CLI, and TUI
all surface a veto as `stop_blocked` with the reason.

```js
harness.on("stop", (input) => {
  // input: {session, lastText}. A hook sees only its input JSON,
  // so a stop hook judges the final answer itself (a check that
  // needs the workspace runs as a tool hook, not here); return a
  // reason to veto, or undefined to let the turn end.
  if (input.lastText.includes("tests pass")) return "tests have not been run in this session";
});
```

Separately, the loop marks a task blocked on its own: after three failed tool attempts
without proven state or result progress, the turn ends with the structured
terminal reason `"blocked"`. Denials and refusals count. Successful reads and
unchanged writes do not reset failures; a proven workspace change after a
successful mutating tool or a successful rerun of a previously failing
invocation does. Background failures use the same guard.

| Hook | Input | Return | On failure |
| --- | --- | --- | --- |
| `tool_call` | `{tool, args}` | allow / `{deny}` / `{args}` | **deny the call** (fail closed) |
| `tool_result` | `{tool, args, result, error}` | replacement string | keep the original result |
| `before_agent_start` | `{session, mode}` | string to inject | skip the contribution |
| `context` | `{session, mode, messages}` | rewritten list | keep the original history |
| `session_before_compact` | `{session, messages: count}` | instruction string | skip the instruction |
| `session_start` | `{session}` | ignored | warn only |
| `session_switch` | `{session, previous}` | ignored | warn only |
| `stop` | `{session, lastText}` | block reason, or empty to allow | skip the hook (fail open) |

## Modes (plan mode)

The loop's tool set has two modes: `default` (all tools) and `plan`
(read-only — `write`, `edit` and `bash` are removed; plugin tools
stay, because a JS tool is jailed to its own data dir and needs no
approval). A plugin reads the mode with `harness.getMode()` and
switches it with `harness.setMode("plan" | "default")`; an unknown
mode is an error. Modes switch only between turns, and a switch
queues a reminder in the next turn's persisted context snapshot so the model is
told the tools changed. The mode is session-only: a new or resumed
session starts in `default`, and it is never written to the config
file. The TUI shows a `plan` chip next to the approval-mode chip
while plan mode is on; RPC `get_state` and `agent_settled` carry
`tool_mode`.

The shipped pilot is `.agents/plugins/plan/` — tools
`plan_create` / `plan_step` / `plan_done` / `plan_show` (state in
`data/plan.json`, steps numbered from 1) and commands `/plan` +
`/execute`. The flow: `/plan` → explore (read/grep/glob/webfetch)
and write the plan → review it → `/execute` → the model executes
it. Plan approval is the user's next message ("go ahead"); `/execute`
only switches the mode back. A plan is a reference for the model,
not a contract — plan mode enforces read-only by removing the
mutating tools; it does not force the model to follow the plan once
it is back in default mode.

Cost: moejs is the one non-stdlib dependency outside the TUI, and it
adds ~8 MB to the stripped binary (core harness ~8 MB → ~16 MB).
The shipped pilot is `.agents/plugins/todo/` — `todo_add` /
`todo_list` / `todo_done`, state in `data/todos-<session>.json`.

Tool handlers can return `{text: "...", isError: true}` to report a failure,
or throw an error. `{text: "...", isError: false}` reports success. A plain
string is successful output even when it begins with `Error:`; status never
comes from an output prefix. Result hooks may rewrite text but cannot turn a
failed execution into success.

`harness.getSession()` returns the current session id (empty in a standalone
registry). The built-in plan and todo plugins store `plan-<session>.json`
and `todos-<session>.json` separately for each session; a standalone registry
uses `default` in place of the session id. Existing project-wide `plan.json`
and `todos.json` files are retained but are not imported automatically, so a
fresh session cannot inherit an old plan or todo list.

`session_rename` receives `{session, previous}` after the transcript is renamed.
A plugin storing state by session id can move it here; return values are ignored,
and errors warn without undoing the transcript rename. The built-in plan plugin
moves the plan and retires its old filename; the todo plugin does the same
for its list.
