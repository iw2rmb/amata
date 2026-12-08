# Engine

This document describes the shipped `amata` engine behavior in this repository.

## Summary

`amata` provides these commands and version output:

```text
amata run <spec.yaml> [--workspace <dir>] [--set key=value ...] [--run-id <id>] [--out <auto|jsonl>]
amata resume <run-id> [--out <auto|jsonl>]
amata validate <spec.yaml>
amata --version
```

`--version` prints the version embedded from `VERSION` (for example, `v0.4.5`)
and exits without loading a workflow.

The current implementation includes durable on-disk run state, one shared expression/template runtime, response value and schema handling, eleven built-in executors (`shell`, `expr`, `assert`, `data.get`, `codex`, `claude`, `crush`, `nessy`, `git.inspect`, `git.commit`, and `polling.short`), and first-version control blocks (`switch`, `call`, and `for_each`) over a deterministically planned resumable flow stack.

## Workflow Spec

Supported top-level fields:

```yaml
version: amata/v1
name: sample
entry: main
workspace:
  root: .
  state_dir: .amata
params: {}
defaults: {}
schemas: {}
flows:
  main:
    steps: []
```

Current behavior:
- `version`, `name`, `entry`, and `flows` are required.
- `entry` must name a flow present in `flows`.
- Any scalar node may use `!include <path[#/pointer]>` to include YAML from another file before strict spec decode.
- Include paths resolve relative to the including file unless absolute.
- Include fragments use JSON Pointer syntax (for example `!include ./flows.yaml#/flows/main`).
- Include cycles fail with an explicit include-cycle error.
- `flows` may include named subflows that are reachable through `type: call`, `call: <flow>`, and synthetic `switch` and `for_each` child frames.
- `workspace.root` and `workspace.state_dir` are accepted and normalized before execution.
- `params` are exposed to expressions and templates under `ctx.params`.
- Repeated `--set key=value` flags override declared `spec.params` entries for the launched run and persist inside the stored normalized spec.
- `defaults` are parsed and persisted. Agent executors currently interpret `defaults.cwd`, `defaults.env`, and `defaults.executors.codex|claude|crush|nessy`. Stall policy defaults are read from `defaults.executors.<step-type>.stall` when a step omits `stall`. Agent structured-output recovery defaults are read from `defaults.executors.codex|claude|crush|nessy.structured_retry`.
- `defaults.tpm` is optional and may be either a positive number or an object with `rate` and optional `retries`; for Codex it controls retries for rate limits and recognized transient-capacity failures.
- `defaults.tpm.rate` is optional and when set must resolve to a positive number.
- `defaults.tpm.retries` must resolve to a non-negative integer and represents extra retries after the first attempt. Without an explicit value, rate-limit failures have one retry when `defaults.tpm` is set, and high-demand failures have three retries even when `defaults.tpm` is absent.
- Object form requires at least one of `rate` or `retries`.
- `defaults.executors.<agent>.structured_retry.attempts` is optional, defaults to `3`, and must resolve to an integer greater than or equal to `1`. It is the total number of provider attempts, including the first attempt.
- `defaults.executors.<agent>.structured_retry.prompt` is optional and must resolve to a non-empty string. When omitted, the engine uses its built-in schema-recovery prompt with the resolved `response.schema` JSON.
- `schemas` provides workflow-local JSON Schema definitions for inline `response.schema` refs.
- Built-in step definitions are validated at spec load time against embedded JSON Schema files shipped under `schemas/*.amata.schema.json`.
- Shared step-schema fragments such as stall-policy and string-or-expression shapes are factored into separate embedded schema files under `schemas/`.
- Built-in step schemas may also carry embedded references to their default step `value` schema when the executor output shape is fixed, such as `shell`, `git.inspect`, and `git.commit`.
- A step may declare `type`, or omit it when one of these shorthands is present:
  - `command` -> `shell`
  - `expr` -> `expr`
  - `assert` -> `assert`
- Additional built-in shorthands expand to their canonical field form:
  - `call: <flow>` -> `type: call` plus `flow: <flow>`
  - `shell: <command>` -> `type: shell` plus `command: <command>`
  - `data.get: <file>` -> `type: data.get` plus `file: <file>`
  - `switch: <cases>` -> `type: switch` plus `cases: <cases>`
  - `codex: <prompt>` -> `type: codex` plus `prompt: <prompt>`
  - `claude: <prompt>` -> `type: claude` plus `prompt: <prompt>`
  - `crush: <prompt>` -> `type: crush` plus `prompt: <prompt>`
  - `nessy: <prompt>` -> `type: nessy` plus `prompt: <prompt>`
- `when` resolves through the shared expression runtime and must evaluate to a boolean. `false` skips the step before executor dispatch.
- `switch` and `for_each` still require an explicit `type`.

## Expression Runtime

The shared runtime context is exposed at `ctx`:
- `ctx.spec.path`
- `ctx.spec.dir`
- `ctx.workspace.root`
- `ctx.workspace.state_dir`
- `ctx.params`
- `ctx.env`
- `ctx.prev`
- `ctx.item`
- `ctx.index`

`ctx.env` contains environment variables from the current Amata process (including `resume` invocations).

`ctx.prev` contains the last succeeded step result in the current flow frame:
- `index`
- `type`
- `status`
- `value`
- `meta` (control-step metadata for `call`, `switch`, and `for_each`)
- `error`
- `artifacts.stdout`
- `artifacts.stderr`
- `artifacts.files`
- `prev`

For control steps, `ctx.prev.value` is normalized to the child payload (including recursive unwrapping across nested control-step returns) and control metadata is exposed separately at `ctx.prev.meta`.

`ctx.prev.prev...` walks prior succeeded steps visible in the current frame. Child frames inherit the caller's full current chain and extend it locally. Skipped and failed steps are not linked into the chain.

Declared step `id` values remain diagnostics-only. Expressions cannot read `ctx.prev.id`, `ctx.prev.prev.id`, or use step ids as data-flow references.

The same resolver is used for:
- `expr`
- `when`
- `expect`
- shell `command`, `cwd`, and `files`
- `call.flow`
- `for_each.items`

Expression-bearing scalar positions also support two whole-scalar shorthands:
- A value starting with `$.` resolves as a Starlark expression rooted at `ctx`.
- A value starting with `$$` escapes that shorthand and becomes a literal string with one leading `$`.

Strings containing `{{ ... }}` use the same evaluator for template interpolation. A template consisting of one expression returns that raw JSON-like value instead of stringifying it, so array and object values can flow through templated scalar fields unchanged.

## Workspace and Run Layout

Workspace resolution rules:
- `run` resolves the spec path to an absolute path first.
- `--workspace` defaults to `.`.
- The workspace root therefore resolves relative to the CLI process working directory unless an explicit `--workspace` value is provided.
- `workspace.root` from the spec is still parsed and persisted, but CLI launches normalize the effective root from `--workspace`.
- `--set key=value` overrides only declared `params` keys and decodes each value through YAML scalar or collection parsing before persistence.
- `workspace.state_dir` defaults to `.amata`. Relative values resolve from the normalized workspace root.

Each run persists under:

```text
<workspace.state_dir>/runs/<run-id>/
  spec.yaml
  events.ndjson
  snapshot.json
  artifacts/
```

`spec.yaml` stores:
- the launch command (`run`)
- the run id
- the run directory
- the original spec path
- the normalized workspace config
- the normalized workflow spec

## Execution and Durable State

Execution rules:
- The runner starts from the entry flow and may push child frames for `switch` branches, `call` subflows, and `for_each` body iterations.
- Steps run strictly in order within each flow frame.
- `switch` branch frames are planned before execution and keep stable synthetic flow names across nested branches and `resume`.
- A new child frame starts with the caller's current `ctx.prev`, then updates only within that frame until it returns.
- Every durable state transition is appended to `events.ndjson`.
- `snapshot.json` is rewritten after each appended event.
- Durable frame state uses stable frame ids plus flat previous-step refs; recursive `ctx.prev` chains are rebuilt from those refs at runtime and on `resume`.

The event log uses eight event kinds:
- `run_initialized`
- `run_resumed`
- `frame_pushed`
- `control_continued`
- `control_returned`
- `step_started`
- `step_recorded`
- `run_finished`

Snapshot rebuild rules:
- If `snapshot.json` is missing, the runner rebuilds it from `events.ndjson`.
- If `snapshot.json` is corrupt, the runner rebuilds it from `events.ndjson` and rewrites the snapshot.
- Out-of-order `step_recorded` events are rejected.

Resume rules:
- `resume` scans the current working directory subtree for `runs/<run-id>/spec.yaml`.
- No match returns a not-found error.
- Multiple matches return an ambiguity error.
- A succeeded run returns the stored terminal snapshot without appending new events.
- A failed run returns the stored failure without appending new events.
- If the latest durable step is failed but no terminal run failure was recorded yet, `resume` records `run_finished` as failed and stops without executing later steps.
- Otherwise `resume` appends `run_resumed` and continues from the first missing step.

Step context rules:
- Executors receive the normalized workspace, run directory, frame id, spec path, current step, and the last succeeded step result.
- Skipped and failed steps are never exposed as the previous step context.
- Executor-managed checkpoint cleanup runs only after the matching `step_recorded` event is durably appended.

## Live Progress Stream

`amata run` and `amata resume` emit a live in-memory progress stream in parallel with durable state writes.

Stream contract:
- The live stream is best-effort UI data only. `events.ndjson` and `snapshot.json` remain the only durable resume source of truth.
- `run` emits `run_started`, then paired `step_started` and `step_finished` events for each executed control or executor step, then one terminal `run_finished`.
- `resume` emits `run_resumed` instead of `run_started`, seeds `snapshot.active` with unfinished parent control steps reconstructed from durable frames, then continues with normal `step_finished`, `step_started`, and terminal `run_finished` events.
- In-memory live events carry a full `snapshot` with `run_id`, current run `status`, `active` steps, completed `steps`, and terminal `failure` when present.
- Failed `codex` and `claude` steps may include `step.error.details.provider_error` with normalized provider fields (`message`, `type`, `param`, `code`).
- Nested `switch`, `call`, and `for_each` execution is represented as stacked active steps in event snapshots. Child finishes arrive before the enclosing control step finish.

CLI stream split:
- `--out auto` keeps `stdout` machine-readable and prints only the run id for both `run` and `resume`.
- `--out auto` writes live progress rendering to `stderr`.
- `--out auto` (default) keeps renderer-based `stderr` output (TTY Bubble Tea, non-TTY plain text).
- `--out jsonl` writes one JSON record per line to stdout. Lifecycle records carry the run and step status, the starting step description, and any failure.
- `step_output` records carry the run ID, step, execution label, stream, and detail. Agent stdout objects retain their native JSON structure. Shell output, stderr, and unstructured provider output use text. Recognized agent actions and stderr lines can include a short summary.
- Each stream emits complete lines as they arrive. The final partial line is emitted when its executor returns. Lines larger than 16 KiB stream as text fragments with one-based `part`. The final fragment includes the total `parts`. Concatenate the fragments for the same execution label and stream to recover the line.
- Step values, snapshots, complete prompts and artifact paths remain available in run state and artifacts.
- `--out jsonl` leaves `stderr` for command errors only.
- The default CLI renderer uses Bubble Tea only when `stderr` is a TTY. Non-TTY `stderr` falls back to a plain line renderer with the same event order and descriptor data.
- Both renderers suppress nested control-step scaffolding in the user-facing output. Recursive `call`/`switch`/`for_each` frames nested under another control step are omitted from rendered history, and nested descriptor-less `expr` steps are omitted alongside them.
- For completed `git.commit` steps, the default renderer places `<shortCommit> <message>` on the headline and renders `+<ins> -<del> files: <n>` as the first detail line before per-file stats.
- For `codex`, `claude`, `crush`, and `nessy` prompt details, the default renderer uses `glamour/v2` markdown rendering, adds one blank line of top padding plus one character of left padding inside the prompt block, caps prompt wrapping at 80 columns, uses dim white body text, and keeps code blocks white.
- Running `codex` steps render collapsed Prompt/Thinking/Shell rows by default (`[P]rompt`, `[T]hinking`, `[S]hell`), each sourced from live artifacts/events and expandable in TTY mode via `p`, `t`, and `s`.

Renderer metadata guarantees:
- Every `step_started` and `step_finished` event includes `flow`, `index`, `type`, `status`, and step artifacts/value/error fields that match the live transition being reported.
- Renderers may rely on `descriptor.primary_text`, `descriptor.detail_text`, and `descriptor.final_summary_details` when present, but must tolerate any field being absent for unsupported or failed descriptor resolution paths.
- `call` guarantees the resolved target flow in `primary_text` and in the completed-line summary.
- `switch` guarantees the case count while running, then either `case <n>` or `no match` in the completed-line summary.
- `for_each` guarantees the resolved item count in `primary_text` and in the completed-line summary.
- `shell` guarantees the resolved command in `primary_text` and `exit <code>` in the completed-line summary.
- `data.get` guarantees the resolved file path in `primary_text`.
- `assert` guarantees the resolved assertion text in `primary_text`, optional resolved message lines in `detail_text`, and `passed` or `failed` in the completed-line summary.
- `codex`, `claude`, `crush`, and `nessy` put the configured model and supported reasoning in `primary_text`. They put the resolved prompt in `detail_text`.
- `git.inspect` guarantees the resolved `cwd` while running, then a completed-line summary of `clean`, `not repo`, or `<n> files`, with changed file paths in `detail_text` when applicable.
- `git.commit` guarantees the resolved commit message in `detail_text` while running. After a commit it guarantees `shortCommit` plus `files <n> +<ins> -<del>` in the completed-line summary, with per-file `+<ins> -<del> path` lines in `detail_text`. When no commit is created it guarantees `no files changed`.

## Control Blocks

### `switch`

Supported fields:
- `switch`: shorthand for `cases`
- `type: switch`
- `cases`: required ordered list of branches

Behavior:
- Each case may declare `when` and `steps`.
- `when: <expr>` is shorthand for `when: {expr: <expr>}`.
- `default: <expr>` is an alias for `when: {expr: <expr>}` on a branch object. An unconditional fallback branch still omits both `when` and `default`.
- Cases are evaluated in order and only the first matching branch runs.
- The selected branch runs in a child flow frame.
- The step succeeds with a structured `value` containing `matched`, `case`, `status`, `value`, `error`, and `artifacts` from the nested branch result.
- `case` is the zero-based index of the matched branch.
- When no case matches, the step still succeeds with `matched: false` and `case: null`.
- In expression context for downstream steps, the nested branch payload is available at `ctx.prev.value` and control metadata is available at `ctx.prev.meta`.

### `call`

Supported fields:
- `type: call`
- `call`: shorthand for `flow`
- `flow`: required expression-bearing string naming the target flow

Behavior:
- The target flow runs in a child frame that starts with the caller's current `ctx.prev`.
- The child frame returns one structured `value` containing `flow`, `status`, `value`, `error`, and `artifacts` from the nested flow result.
- In expression context for downstream steps, the returned child payload is available at `ctx.prev.value` and control metadata is available at `ctx.prev.meta`.

### `for_each`

Supported fields:
- `type: for_each`
- `items`: required expression-bearing value that must resolve to an array
- `steps`: required ordered list of loop-body steps
- `as`: optional string alias for the current item

Behavior:
- The loop evaluates `items` once before the first iteration.
- Each iteration runs the loop body in a child frame with the caller's current `ctx.prev`.
- Inside the loop body, the current item is exposed as `ctx.item`, the zero-based position as `ctx.index`, and when `as` is provided the same item is also exposed as `ctx.<as>`.
- The step succeeds with a structured `value` containing `count`, `index`, `item`, `as`, `status`, `value`, `error`, and `artifacts` from the final iteration body result.
- When `items` resolves to an empty array, the step still succeeds with `count: 0`, `index: null`, and `item: null`.
- In expression context for downstream steps, the final iteration payload is available at `ctx.prev.value` and loop metadata is available at `ctx.prev.meta`.

## Built-in Executors

### `shell`

Supported fields:
- `shell`: shorthand for `command`
- `command`: required string or string array
- `cwd`: optional string
- `files`: optional map of artifact name to file path

Behavior:
- A string `command` runs as `sh -lc <command>`.
- An array `command` runs as an argv-style process.
- `command`, `cwd`, and `files` values resolve through the shared expression/template runtime before execution.
- `cwd` defaults to `workspace.root`. Relative values resolve from `workspace.root`.
- `stdout` and `stderr` are always captured under the run artifact directory.
- `files` copies named files into the run artifact directory after the command exits.
- The step succeeds with `value.exitCode`.
- Command failure or artifact-capture failure marks the step failed.

### `expr`

Supported fields:
- `expr`: required

Behavior:
- The executor resolves `expr` through the shared Starlark/template runtime.
- Successful results are returned as JSON-like values (`nil`, booleans, strings, numbers, arrays, and objects).

### `assert`

Supported fields:
- `assert`: required expression-bearing value that must resolve to a boolean
- `message`: optional string

Behavior:
- `assert` resolves through the shared Starlark/template runtime.
- `true` succeeds with `value: true`.
- `false` fails with code `assertion_failed`.
- `message`, when present, resolves through the shared runtime and becomes the failure message.

### `data.get`

Supported fields:
- `type: data.get`
- `data.get`: shorthand for `file`
- `file`: required expression-bearing string
- `format`: optional expression-bearing string (`json`, `yaml`, or `yml`)
- `query`: optional expression-bearing string (gojq expression, defaults to `.`)
- `default`: optional fallback value resolved through the shared runtime when the query returns no results
- `cwd`: optional string

Behavior:
- `file`, `format`, `query`, and `cwd` resolve through the shared expression/template runtime before execution.
- Relative `file` paths resolve from `cwd` (or `workspace.root` when `cwd` is omitted).
- `format` defaults from the file extension (`.json` -> JSON, `.yaml`/`.yml` -> YAML, otherwise YAML).
- The executor parses the document and runs `query` through `gojq`.
- The query must produce zero or one result. Multiple results fail with `query_failed`.
- When the query yields no result and `default` is present, the step succeeds with the resolved `default` value.
- When the query yields no result and `default` is omitted, the step fails with `query_empty`.
- Failure codes are deterministic by stage: `invalid_file`, `read_failed`, `invalid_format`, `parse_failed`, `invalid_query`, `query_failed`, and `invalid_default`.

### `codex`

Supported fields:
- `type: codex`
- `codex`: shorthand for `prompt`
- `prompt`: required expression-bearing string
- `model`: optional string after applying `defaults.executors.codex`; when omitted, Codex CLI chooses its configured default model
- `reasoning`: optional string
- `cwd`: optional string
- `env`: optional map of environment variable names to string values

Behavior:
- `prompt`, `model`, `reasoning`, `cwd`, and `env` resolve through the shared expression/template runtime before execution.
- `cwd` falls back to `defaults.cwd`, then `workspace.root`.
- `codex exec --json` is invoked with the rendered prompt on stdin.
- Codex rate-limit (`429`) failures retry when `defaults.tpm` is set. The recognized high-demand message `We're currently experiencing high demand, which may cause temporary errors.` retries by default, including the typographic apostrophe variant. The runner waits 60 seconds before each retry. An explicit `defaults.tpm.retries` sets the limit for both failures; otherwise high-demand failures allow three retries and rate-limit failures allow one.
- These failures share one retry budget. When a provider continuation session id is available, the runner resumes that codex session with prompt `continue`.
- Without a continuation session id, high-demand failures use fresh attempts up to the retry limit. Rate-limit failures allow only one fresh retry attempt.
- When `response.schema` targets `value`, the executor accepts either an inline schema/ref or a path-like string to a `.json` schema file relative to the workflow file.
- Inline Codex schemas are expanded into a provider-safe object schema artifact before `codex exec --output-schema`.
- File-backed Codex schemas are normalized into a step-local provider schema artifact before `codex exec --output-schema`.
- Codex provider schema artifacts preserve the authored response schema; engine-owned fields are not injected.
- Raw provider stdout, stderr, the rendered prompt, the final transcript, and provider metadata persist as step artifacts.
- Provider `type:error` stdout envelopes are normalized into `stderr` JSONL lines as `{"type":"error","error":{"message","type","param","code"}}`.
- Prompt artifact files are stored under the `prompt` artifact name (markdown content).
- `stdout.txt` and `stderr.txt` are streamed to disk during execution so they are readable before the step completes.
- Without `response.schema`, the step `value` is the raw final transcript text.

### `claude`

Supported fields:
- `type: claude`
- `claude`: shorthand for `prompt`
- `prompt`: required expression-bearing string
- `model`: required string after applying `defaults.executors.claude`
- `reasoning`: optional string
- `cwd`: optional string
- `env`: optional map of environment variable names to string values

Behavior:
- `prompt`, `model`, `reasoning`, `cwd`, and `env` resolve through the shared expression/template runtime before execution.
- `cwd` falls back to `defaults.cwd`, then `workspace.root`.
- `claude -p --verbose --output-format stream-json --include-partial-messages --permission-mode bypassPermissions --model <model>` is invoked with the rendered prompt on stdin.
- Claude step execution always requests structured output. When `response.schema` is provided it is passed through as `--json-schema`; otherwise the executor injects a default schema:
  - `{"type":"object","additionalProperties":false,"required":["summary"],"properties":{"summary":{"type":"string","$comment":"One-liner summary"}}}`
- Raw provider stdout, stderr, the rendered prompt, the final transcript, and provider metadata persist as step artifacts.
- Provider `type:error` stdout envelopes are normalized into `stderr` JSONL lines as `{"type":"error","error":{"message","type","param","code"}}`.
- `stdout.txt` and `stderr.txt` are streamed to disk during execution so they are readable before the step completes.
- The step `value` is always resolved from structured output (`response.from` still controls downstream response resolution when explicitly set).

### `crush`

Supported fields:
- `type: crush`
- `crush`: shorthand for `prompt`
- `prompt`: required expression-bearing string
- `model`: required string after applying `defaults.executors.crush`
- `cwd`: optional string
- `env`: optional map of environment variable names to string values

Behavior:
- `prompt`, `model`, `cwd`, and `env` resolve through the shared expression/template runtime before execution.
- `cwd` falls back to `defaults.cwd`, then `workspace.root`.
- `reasoning` is not a recognized field on `type: crush` steps; the step schema uses `additionalProperties: false`, so a spec that declares `reasoning` on a crush step is rejected at spec-load time with a validation error before execution begins. At runtime, if `reasoning` reaches provider request resolution via defaults or other means, the executor fails the step with code `unsupported_option`.
- `crush run --yolo --quiet --model <model>` is invoked with the rendered prompt on stdin.
- When `response.schema` targets `value`, the executor appends engine-owned JSON instructions to the prompt (`prompt_fallback` structured-output mode) and parses the JSON object from the final transcript.
- Raw provider stdout, stderr, the rendered prompt, the final transcript, and provider metadata persist as step artifacts.
- `stdout.txt` and `stderr.txt` are streamed to disk during execution so they are readable before the step completes.
- Without `response.schema`, the step `value` is the raw final transcript text.

### `nessy`

Supported fields:
- `type: nessy`
- `nessy`: shorthand for `prompt`
- `prompt`: required expression-bearing string
- `model`: optional string after applying `defaults.executors.nessy`
- `cwd`: optional string
- `env`: optional map of environment variable names to string values

Behavior:
- `nessy --auth-type openai --approval-mode auto-edit --allowed-tools run_shell_command --output-format stream-json` receives the rendered prompt through stdin. This preserves leading dashes and multiline text without option parsing.
- When `model` is configured, Amata adds `--model <model>`. Otherwise, Nessy uses its configured model.
- `prompt`, `model`, `cwd`, and `env` use the shared expression/template runtime and agent defaults.
- `reasoning` is not supported. The step schema rejects it; a value supplied through provider defaults fails with `unsupported_option`.
- When `response.schema` targets `value`, Amata appends JSON instructions to the prompt and parses the terminal Nessy result with the shared structured-output parser.
- Structured-output recovery starts a fresh Nessy process with the recovery prompt.
- Without `response.schema`, the step value is the text of the terminal Nessy result.
- The native event stream and stderr are saved in the stdout and stderr artifacts. Amata also saves the rendered prompt, transcript, and provider metadata.

### `git.inspect`

Supported fields:
- `type: git.inspect`
- `cwd`: optional string

Behavior:
- `cwd` resolves through the shared expression/template runtime before execution.
- `cwd` defaults to `workspace.root`.
- Relative `cwd` values resolve from `workspace.root`.
- The executor returns `value.isRepo`, `value.hasDiff`, and `value.files` from one repository status snapshot.
- `value.files` is a sorted array of repo-relative paths and includes untracked files.
- When `cwd` is not inside a Git work tree, the step still succeeds with `value.isRepo: false`, `value.hasDiff: false`, and `value.files: []`.

### `git.commit`

Supported fields:
- `type: git.commit`
- `message`: required string
- `body`: optional string
- `cwd`: optional string
- `exclude_paths`: optional array of repo-relative path prefixes

Behavior:
- `message`, `body`, `cwd`, and `exclude_paths` items resolve through the shared expression/template runtime before execution.
- When `body` is provided and not empty, the commit uses `message` as the subject line and `body` as the description body.
- `cwd` defaults to `workspace.root`.
- Relative `cwd` values resolve from `workspace.root`.
- The executor fails with `not_git_repo` when `cwd` is not inside a Git work tree.
- Candidate paths come from one repository snapshot that includes untracked files.
- `exclude_paths` use normalized repo-relative directory-prefix matching instead of raw Git pathspec behavior.
- `workspace.state_dir` is excluded by default when it sits inside the target repository tree.
- Only the included candidate path set is staged and committed, so unrelated staged changes outside that set are not absorbed into the engine commit.
- The typed Git adapter uses `go-git` for repo discovery and status inspection, with the Git CLI limited to the internal mutation path needed for staged path-scoped commits.
- The step returns `value.committed`, `value.commit`, and `value.paths`.
- When no included changed paths remain after filtering, the step succeeds with `value.committed: false`, `value.commit: null`, and `value.paths: []`.
- When included paths remain but no stageable paths are left after pathspec sanitization, the step succeeds with `value.committed: false`, `value.commit: null`, and `value.paths: []`.
- When stageable paths remain but staging them produces no staged diff, the step succeeds with `value.committed: false`, `value.commit: null`, and `value.paths` set to staged repo-relative paths.

### `polling.short`

Supported fields:
- `type: polling.short`
- `request.url`: required string or expression
- `request.method`: optional string or expression (default `POST`)
- `request.headers`: optional map of string or expression values (default `{}`)
- `request.body`: optional value
- `request.timeout`: optional string or expression duration (default `30s`)
- `confirm.url`: required string or expression
- `confirm.method`: optional string or expression (default `GET`)
- `confirm.headers`: optional map of string or expression values (default `{}`)
- `confirm.interval`: optional string or expression duration (default `3s`)
- `confirm.timeout`: optional string or expression duration (default `20m`)
- `confirm.request_timeout`: optional string or expression duration (default `30s`)
- `done_when`: required expression-bearing value that must resolve to boolean
- `success_when`: required expression-bearing value that must resolve to boolean

Behavior:
- The executor runs one `request` call, then polls `confirm` until `done_when` becomes `true`.
- The first `confirm` attempt runs immediately after a successful `request`; `confirm.interval` applies only between later attempts.
- `confirm.url` may template from request/confirm state through `ctx.value`, where the current polling value is:
  - `ctx.value.request.response.status|headers|value`
  - `ctx.value.confirm.attempts`
  - `ctx.value.confirm.response.status|headers|value`
- HTTP response body decoding is deterministic: empty/whitespace body -> `null`; valid JSON -> decoded JSON value; otherwise raw string.
- `request` and each `confirm` call must return HTTP 2xx; non-2xx responses fail with `request_http_status` or `confirm_http_status`.
- Confirm timeout is wall-clock from the first successful request and persists across resume. Per-attempt confirm timeout is capped by remaining confirm budget.
- Checkpoints are persisted after a successful request, after each successful confirm attempt, and after terminal success/failure, keyed by `(run_dir, frame_id, step_index)`.
- Resume startup behavior is deterministic: missing checkpoint runs request; valid non-terminal checkpoint resumes confirm without rerunning request; valid terminal checkpoint returns terminal result without extra HTTP; invalid or unreadable checkpoint fails with `invalid_checkpoint`.
- Step value shape is:
  - `value.request.response.status|headers|value`
  - `value.confirm.attempts`
  - `value.confirm.response.status|headers|value`
- Deterministic failure codes are `invalid_request`, `invalid_confirm`, `request_failed`, `request_http_status`, `confirm_failed`, `confirm_http_status`, `invalid_done_when`, `invalid_success_when`, `polling_unsuccessful`, `confirm_timeout`, and `invalid_checkpoint`.

## Response Resolution and Schema Validation

Steps may declare:

```yaml
response:
  from: value | stdout | stderr | stdout_lines | stderr_lines | artifact:<name>
  schema: <json-schema-object-or-ref-or-path>
```

or the schema-only shorthand:

```yaml
response: <json-schema-object-or-ref-or-path>
```

Current behavior:
- `response.from` defaults to `value`, which preserves the executor-native structured result.
- `stdout`, `stderr`, `stdout_lines`, `stderr_lines`, and named artifact sources read the captured artifact contents and publish them as step `value`.
- `stdout_lines` and `stderr_lines` split the captured text into newline-delimited string arrays.
- Artifact-backed values JSON-decode when the artifact contains valid JSON; otherwise they stay plain strings.
- `response.schema` validates the resolved `value` before `expect` runs or later steps can consume `ctx.prev.value`.
- `response.schema` may use workflow-owned refs such as `#/schemas/review_result`.
- `response.schema` may also be a path-like string to a `.json` schema file, resolved relative to `ctx.spec.dir`.
- `response: <schema>` is equivalent to `response: {schema: <schema>}`.
- Named schemas support the local shorthand forms used in the design examples, such as `approved: boolean`.
- For Codex structured output, the resolved top-level response schema must be an object schema. Provider-unsupported schema keywords fail the step with `invalid_response_schema` before `codex exec` runs.
- Invalid response schemas fail the step with `invalid_response_schema`.
- Schema mismatches fail the step with `response_schema_mismatch`.
- Raw stdout, stderr, and named file paths remain available under `artifacts`.

## Agent Roles

Define an ordered fallback chain under `defaults.agents.roles`:

```yaml
defaults:
  agents:
    roles:
      coder:
        - codex:
            - model: gpt-5.3-codex
            - model: gpt-6-astra
        - nessy
        - claude:
            model: opus-5
        - nessy: glm53
```

Invoke the role like an agent:

```yaml
- coder: |
    Implement the migration.
```

`type: coder` with `prompt` is also supported, including inside `switch`,
`for_each`, and called flows. Role names cannot shadow built-in step names or
built-in step fields.

- Entries run in order. An agent can have one settings object, a model string,
  or an ordered list of settings. A bare agent inherits its executor defaults.
- Step fields override candidate settings, which override
  `defaults.executors.<agent>`. Environment maps merge by key.
- For role invocations, candidate settings and step fields not allowed by the
  selected executor schema are ignored during validation and execution. For
  example, a shared `reasoning: high` reaches Codex and Claude, but is omitted
  for Nessy and Crush. Supported fields still require valid values. Direct
  executor steps remain strict about unsupported fields.
- Each candidate keeps the existing provider retry, structured-output recovery,
  stall, response validation, and expectation behavior. Fallback starts only after
  that candidate fails, including its retries. `stall: rerun` remains unbounded.
- Adjacent candidates using the same agent retain repository changes. Codex,
  Claude, and Nessy resume the preceding session when one is available. Without
  a session, the next candidate receives the original step prompt. Crush starts
  fresh because its adapter does not expose continuation.
- Changing agents retains all repository changes from preceding attempts and
  starts a fresh session with the original step prompt. Agent fallback does not
  require a Git repository.
- The first successful candidate completes the step. Exhausting the chain records
  the last failure and retains its changes, as an ordinary failed step does.
  Cancellation stops execution. An attempt that does not stop after cancellation
  prevents further fallback.
- Attempt artifacts use distinct directories. Durable state still records one
  final step result; interrupted-run resume behavior is unchanged.

Nessy invocations enable chat recording and assign an explicit session ID.
Model fallback uses `nessy --resume <session-id>`; a new invocation uses a new ID.

## Agent Structured Output Recovery

Defaults-only configuration:

```yaml
defaults:
  executors:
    codex:
      structured_retry:
        attempts: 3
```

When `prompt` is omitted, the built-in retry prompt is:

```text
Your previous response did not satisfy the required response schema.
Respond only with a JSON value that matches the required schema.
Do not include prose, markdown, or commentary.

Required JSON Schema:
<resolved response.schema JSON>
```

Current behavior:
- Recovery applies only to `codex`, `claude`, `crush`, and `nessy` steps that declare `response.schema` with `response.from: value` or omit `response.from`.
- Recovery does not apply to non-agent executors, `response.from: stdout`, `stderr`, line sources, or named artifacts; those response validation failures remain fail-fast.
- The runner retries provider parse failures (`invalid_provider_output`) and runtime response schema mismatches (`response_schema_mismatch`).
- When `structured_retry.prompt` is omitted, the built-in retry prompt includes the resolved `response.schema` JSON, including workflow-local `#/schemas/...` refs and the Codex provider schema shape.
- When `structured_retry.prompt` is set, it replaces the built-in schema-bearing retry prompt.
- `attempts` is the total attempt count. `attempts: 1` disables recovery retry while keeping normal fail-fast validation.
- Invalid `structured_retry` defaults fail the step before provider execution with `invalid_defaults`.
- Intermediate malformed attempts are preserved as attempt artifact directories only. Durable state records one final `step_recorded` result after recovery succeeds or attempts are exhausted.
- Codex transient-provider retry keeps precedence over structured-output recovery. A recognized rate-limit or transient-capacity failure follows the `defaults.tpm` wait-and-retry path first.
- Codex and Claude recovery attempts resume the provider session when the previous attempt metadata includes `continuation_session_id`; otherwise they retry with a fresh provider invocation. Crush always retries fresh.
- Provider metadata is written to `provider-metadata.json` and exposes continuation sessions under `continuation_session_id` when the provider reports one.

## Step Conditions and Expectations

- `when` runs before executor dispatch in the normal runtime context.
- `when: <expr>` is shorthand for `when: {expr: <expr>}`.
- `expect` runs only after a succeeded step.
- `expect` extends the normal runtime context with the current step result at `ctx.status`, `ctx.value`, `ctx.error`, and `ctx.artifacts`.
- Those temporary bindings exist only during `expect`; downstream steps still read prior results through `ctx.prev`.
- `expect` must resolve to a boolean. `false` fails the step with code `expectation_failed`.

## Stall Policy

Steps may declare:

```yaml
stall: rerun | error
```

or:

```yaml
stall:
  after: <minutes-or-duration>
  type: rerun | error | call
  flow: <flow-name> # required for type: call
```

Current behavior:
- `stall` is optional and applies to normal executor steps such as `shell`, `data.get`, `codex`, `claude`, `crush`, `nessy`, `git.inspect`, `git.commit`, and `polling.short`.
- String form defaults to `after: 15` minutes.
- Object form defaults to `type: rerun` and `after: 15` minutes when omitted.
- `after` accepts either a numeric minute value such as `15` or a duration string such as `30s` or `5m`.
- `rerun` cancels the stalled executor attempt and starts the same step again with the same resolved inputs.
- When `rerun` triggers, live progress emits an intermediate failed `step_finished` for the canceled attempt, then an immediate restarted `step_started` whose descriptor headline begins with `<after> RERUN <next>/INF`.
- `error` cancels the stalled executor attempt and fails the run with code `step_stalled`.
- `call` cancels the stalled executor attempt and runs the named flow instead; the fallback flow's terminal result becomes the stalled step's result.
- After cancellation, the runner waits up to one second for the in-flight executor attempt to stop. If it does not stop in time, the runner fails the step immediately (`step_stalled` for stall-triggered cancellation; `deadline_exceeded` or `canceled` for run-context cancellation) to avoid indefinite hangs.
- When a step omits `stall`, the runner checks `defaults.executors.<step-type>.stall`.
- Step-level `stall` overrides `defaults.executors.<step-type>.stall`.
- Each execution attempt uses a distinct artifact directory, so repeated loop iterations and reruns do not overwrite prior stdout, stderr, prompt, transcript, or file artifacts.

## Current Limits

Not implemented yet:
- pause and continue
- parallel execution
