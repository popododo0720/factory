# factory harness plugin protocol, version 1

A harness plugin lets factory run agents on a harness (a coding agent CLI
such as pi). A plugin is a container image with:

- an **adapter** (required): a program that drives the harness and speaks the
  protocol below on stdin/stdout;
- a **keeper** (only for a harness with a subscription login): a program that
  keeps the login fresh and prints short-lived credentials.

The protocol is newline-delimited JSON, so a plugin can be written in any
language. This file and the JSON Schema files in [`schema/`](schema/) are the
whole contract. Go types for the same content are in [`adapter.go`](adapter.go).

Check an adapter with:

```
factory adapter-test -- <adapter command> [args]
```

It runs a scripted conversation and lists every rule below that the adapter
breaks, by rule id. `-v` prints the transcript. A plugin conforms when the
command prints `PASS` and exits 0.

## 1. Process

The runner (`factory-runner`, PID 1 of the agent pod) starts the adapter as
its child, writes commands to the adapter's stdin and reads events from its
stdout. **stderr is free-form** and only kept as a log.

Environment:

| Variable | Meaning |
|---|---|
| `FACTORY_AGENT_ID` | agent id |
| `FACTORY_AGENT_NAME` | display name |
| `FACTORY_WORKSPACE` | persistent working directory; also the cwd |
| `FACTORY_SESSION_DIR` | persistent directory private to the adapter; keep one conversation per `session_id` here |
| `FACTORY_BLOB_DIR` | write large content here and refer to it (section 5) |
| `FACTORY_CREDENTIAL_FILE` | only when the harness has a login: the file the runner keeps up to date with the current short-lived credential (the keeper's `credential` value). Re-read it before each model request |
| `FACTORY_SERVER_URL`, `FACTORY_TOKEN` | for the `factory` CLI in `PATH`; the token is scoped to this agent's subtree |

Plus the environment variables of every granted secret.

Model and instructions are **not** in the environment. They arrive with every
turn, so a change made on the server applies to the next turn of a pod that
is already running.

When stdin closes, the adapter exits with status 0 (`process.exit`). It
keeps stdout open and keeps running until then (`process.exit`). Processes the
adapter starts are killed with it.

`factory adapter-test`:

- resolves a relative adapter command from the caller's working directory,
  then starts it with the cwd set to a temporary `FACTORY_WORKSPACE`;
- sets `FACTORY_AGENT_ID`, `FACTORY_AGENT_NAME`, `FACTORY_WORKSPACE`,
  `FACTORY_SESSION_DIR` and `FACTORY_BLOB_DIR` itself, drops every other
  `FACTORY_*` variable of its own environment, and so leaves
  `FACTORY_SERVER_URL` and `FACTORY_TOKEN` unset;
- adds `-env KEY=VALUE` values (secrets the harness needs). The only
  `FACTORY_*` name `-env` accepts is `FACTORY_CREDENTIAL_FILE`; others are a
  setup error (rule `options`). On Windows these names compare without case,
  as the OS does;
- on unix starts the adapter as the leader of its own process group, as the
  runner does; the adapter's parent is a holder process of `adapter-test`'s,
  not `adapter-test` itself. The holder is in that group and kills it when
  the adapter exits or `adapter-test` ends, however it ends (the runner ends
  the group when the adapter exits too). Every line that is on stdout's
  pipe when the group ends is judged, also one another process of the group
  wrote after the adapter exited and before the group ended; what a process
  of the group would write after the group ended is never written. The
  group ends within the exit timeout after stdin closes: an adapter whose
  group still runs then breaks `process.exit`, and what comes after is not
  judged. Once the group has ended, stdout's pipe is read until it is first
  found empty, and no further: a process that left the group and holds
  stdout open is not waited for, and what it writes after that is not read.
  `adapter-test`'s descriptors 3 and 4 do not reach the adapter (the holder
  uses them); from 5 on they do.

## 2. Lines

Every line on stdout is exactly one JSON object followed by `\n`, also the
last one, and at most 16 MiB long (`line.json`). The line is valid UTF-8, and
its object names no key twice (`line.json`; inside `args` and `result` this is
not checked). Every object has a string
`type` from section 4 (`event.type`). A line carries only the fields listed for
its type, each with the listed JSON type, and every required field
(`event.fields`). `null` is never a valid value, except inside `args` and
`result`, which are any JSON. JSON whitespace around the object is allowed.

Numbers:

- **Integer fields** (`protocol`, `step`, `retry_after_s` and the token counts
  in `usage`) are written as plain digits: `^(0|[1-9][0-9]*)$`, at most
  9007199254740991 (2^53-1). No sign, decimal point or exponent: `1.0` and
  `1e0` are invalid.
- **`cost_usd`** is a JSON number that is not negative (`-0` is zero) and
  that Go's `encoding/json` reads into a `float64` without error; that is the
  reference reader of `adapter-test` and the server. Write it the way a JSON
  encoder writes a double (shortest round-trip form, like `0.0123`) and every
  reader agrees. **The value recorded is the one that reader returns.**
  Padded literals with thousands of digits can be rejected or lose precision
  even when their decimal value is small: `1` followed by 100001 zeros and
  `e-100001` is rejected, and `0.` followed by 99999 zeros, `1` and `e100000`
  is read as 0.

[`schema/event.schema.json`](schema/event.schema.json) states the shape of
every line: fields, JSON types, enums, required fields. It cannot state the
notation of numbers, so it accepts a little more (`1.0` where an integer
goes, a `cost_usd` beyond a double). **Where the schema and this document
differ, this document wins**, and `adapter-test` checks this document. With
these rules a standard decoder (in Go, `json.Unmarshal` into `Event`) reads
every valid line.

The adapter does **not** timestamp lines. The runner stamps each line when it
reads it, and that time is stored with the record.

Commands from the runner may gain fields in later versions; the adapter
ignores fields it does not know. Events may not carry unknown fields.
The runner checks each line against this section and section 4 before it
gets a seq, and the server checks it again before it stores it: a line that
fails ends the pod run. So a field that a later version adds needs the
server upgraded first.

## 3. Commands (runner → adapter)

[`schema/command.schema.json`](schema/command.schema.json)

```json
{"type":"turn","turn_id":"t_41","session_id":"s_7","input":"fix issue 12","model":"claude-sonnet-5-5","instructions":"You are lead..."}
{"type":"abort","turn_id":"t_41"}
```

- `turn`: run one turn. `input` absent means empty. `model` is always set and
  never empty. `model` and
  `instructions` are the agent's settings **as configured now**; use them for
  this turn, even if the previous turn had others.
  - `model` is a model identifier in the form the harness registration
    accepts (for pi, `provider/id`). The adapter reports it back **verbatim**;
    it does not swap in an alias or a resolved name.
  - `instructions` is applied the way the harness applies system
    instructions. If the adapter reports a `system_prompt`, the instructions
    appear in it verbatim.
- `abort`: stop the running turn with this `turn_id`. It ends with outcome
  `aborted`. An abort for a turn that is not running is ignored: no output.

The runner sends at most one turn at a time and waits for its `turn_end`
before sending the next.

`turn_id` and `session_id` are **ids**: 1 to 128 ASCII letters, digits, `.`,
`_` and `-`, the first a letter or digit,
`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$` (bytes, code points and UTF-16 units
all count the same here). The runner sends no other. So an id takes a small,
fixed part of a line, holds no path separator, and with a short suffix stays
below the usual 255-byte file name limit. That is all it promises about file
names: an id can still be reserved or collide on some file systems (`CON` on
Windows, `a` and `A` on a case-insensitive volume), so an adapter that keeps a
file per session follows the rules of its volume or names the file by a hash
of the id. `adapter-test` sends ids of the full 128 characters.

## 4. Events (adapter → runner)

```json
{"type":"ready","protocol":1}
{"type":"context","turn_id":"t_41","system_prompt":"...","tools":[{"name":"bash"}],"model":"claude-sonnet-5-5"}
{"type":"step_start","turn_id":"t_41","step":1}
{"type":"delta","turn_id":"t_41","step":1,"channel":"text","text":"Looking at"}
{"type":"tool_start","turn_id":"t_41","step":1,"call_id":"c1","name":"bash","args":{"cmd":"go test ./..."}}
{"type":"tool_end","turn_id":"t_41","call_id":"c1","result":{"stdout":"ok"},"is_error":false}
{"type":"step_end","turn_id":"t_41","step":1,"text":"Looking at the test.","model":"claude-sonnet-5-5","usage":{"input":1200,"output":80}}
{"type":"turn_end","turn_id":"t_41","outcome":"completed","final_text":"Fixed, pushed fix/12."}
```

Strings marked *non-empty* below may not be `""`. `step` is an integer from 1.
`turn_id` is the id of the turn (section 3); a line whose `turn_id` is not an
id breaks `event.fields`.

| type | fields (required in **bold**) | meaning |
|---|---|---|
| `ready` | **`protocol`** | handshake; not a record |
| `context` | **`turn_id`**, **`model`**, `system_prompt`, `tools` (array) | full snapshot of what the next step runs with |
| `step_start` | **`turn_id`**, **`step`** | a model step begins |
| `delta` | **`turn_id`**, **`step`**, **`channel`** (`text`\|`reasoning`), **`text`** | live text; may be dropped |
| `tool_start` | **`turn_id`**, **`step`**, **`call_id`**, **`name`**, `parent_call_id`, `args` (any JSON) | a tool call starts |
| `tool_end` | **`turn_id`**, **`call_id`**, `result` (any JSON), `is_error` | that call ends |
| `step_end` | **`turn_id`**, **`step`**, `text`, `reasoning`, `model`, `usage` | the step ends; `model` is the model that produced it |
| `note` | **`turn_id`**, **`kind`** (`compaction`\|`retry`), `detail` | something that is not a step |
| `turn_end` | **`turn_id`**, **`outcome`**, `final_text`, `error`, `retry_after_s` | the turn ends |

`usage` is `{"input":n,"output":n,"cache_read":n,"cache_write":n,"cost_usd":x}`
with `input` and `output` required and nothing negative.

`delta` lines are live-only and may be dropped by the runner. Every other line
of a turn is a durable record; put the full text of a step in `step_end`.

### Rules

| id | rule |
|---|---|
| `ready.first` | The first line is `ready`, printed before the adapter waits for a command (`adapter-test` waits 30 s by default). |
| `options` | Not an adapter rule: `adapter-test` itself was given a bad command or `-env`. |
| `ready.protocol` | `ready` announces `"protocol": 1`. |
| `ready.once` | `ready` is printed once. |
| `turn.id` | Every other line carries the `turn_id` of the running turn. Nothing is printed between turns. |
| `turn.end` | Every turn gets **exactly one** `turn_end`, within the turn timeout. |
| `turn.completed` | The scripted turns of `adapter-test` (section 7) that are not aborted end `completed`. |
| `turn.outcome` | `outcome` is one of `completed`, `aborted`, `failed`, `limited`, `auth_required`. `failed` carries an `error`. `retry_after_s` only with `limited`. |
| `context.first` | A turn sends `context` before its first `step_start`, and again, between steps, whenever system prompt, tools or model change mid-turn (for example a harness falling back to another model). A harness that cannot read its own system prompt sends what it can and leaves `system_prompt` empty. A turn that ends before any step (`failed`, `limited`, `auth_required`, `aborted`) needs no `context`. |
| `context.model` | The **first** `context` of a turn has exactly the turn's `model`. A later `context` may name another model only because the harness really switched. A `step_end.model`, when sent, equals the model of the latest `context`. |
| `context.instructions` | A non-empty `context.system_prompt` contains the turn's `instructions` verbatim. `adapter-test` cannot see what reaches the model, so this rule does not check an adapter that leaves `system_prompt` empty; report the prompt whenever the harness exposes it. |
| `step.order` | Steps count 1, 2, 3, ... within a turn and do not nest. `delta`, `tool_start` and `step_end` name the open step. A turn that is not aborted ends with no step open. |
| `tool.pair` | Each `call_id` starts once and gets one `tool_end`, before its step ends. `parent_call_id` names a running call. |
| `blob.file` | A blob reference (an object of exactly `blob_file` and `media_type`, section 5) names a regular file (not a symlink) of at most `MaxBlobBytes` directly in `FACTORY_BLOB_DIR` and has a media type. |
| `session.resume` | A `session_id` seen before continues that conversation, in the next turn and after the adapter process restarts. Keep the state in `FACTORY_SESSION_DIR`: `adapter-test` restarts the adapter with the same session directory but a new workspace and blob directory. |
| `session.isolated` | A new `session_id` starts a new conversation that knows nothing of the others. |
| `abort.outcome` | An `abort` that arrives while a step runs (a model request or a tool in flight) ends the turn promptly with outcome `aborted`. A turn that legitimately finished before the abort reached the adapter is not a violation, so `adapter-test` tries up to 3 turns and fails only when none ends `aborted`. |
| `process.exit` | The adapter reads stdin and keeps running with stdout open until stdin closes, then exits with status 0. Exiting earlier, also right after the last turn, breaks this rule. A command the adapter does not read within the turn timeout breaks `turn.end`. |

Outcomes:

- `completed`: the turn finished normally.
- `aborted`: an `abort` stopped it.
- `failed`: anything else went wrong; say what in `error`.
- `limited`: a subscription or rate limit was reached. `retry_after_s` when the
  harness knows it. `0` means the same as leaving it out: the server cools the
  login for its default time.
- `auth_required`: report it only after re-reading `FACTORY_CREDENTIAL_FILE`
  and finding it missing, expired, or rejected by the provider.

## 5. Large content

Never put image or file bytes into an event. Write the file into
`FACTORY_BLOB_DIR` and put this object where the content would go, anywhere
inside `args` or `result`:

```json
{"blob_file": "shot-0012.png", "media_type": "image/png"}
```

**Only an object with exactly these two keys is a blob reference**, and in
one both values must be strings. Any other object, also one with a `blob_file` key next to other
keys, is ordinary data and passes through unchanged; a tool whose own data
has exactly this shape must wrap it (for example in another object) to keep
it from being read as a reference. In a reference, `blob_file` is a plain file
name (no directories) of a regular file, not a symlink, that exists in
`FACTORY_BLOB_DIR` when the line is printed, and `media_type` is a non-empty string. The
file is at most 64 MiB (`MaxBlobBytes`). The
runner uploads the file and rewrites the object into a server reference before
the event is stored.

## 6. Keeper

[`schema/keeper.schema.json`](schema/keeper.schema.json)

The keeper is a long-running command in the login's own pod, the only pod that
mounts the login files. It prints one line to stdout whenever the state
changes, and in any case before the previous credential has less than ten
minutes left.

```json
{"type":"credential","credential":{"access_token":"..."},"valid_until":"2026-11-25T10:30:00Z"}
{"type":"needs_login","why":"no login yet"}
```

- `credential` is whatever the harness's adapter needs to make model requests
  until `valid_until` (RFC 3339). The core never looks inside it; the runner
  writes it to `FACTORY_CREDENTIAL_FILE` in the agent pods.
- It must **not** contain a refresh token or anything else that outlives
  `valid_until`. It is handed to pods that run untrusted work.
- Print `needs_login` when the human has not logged in yet or the login can no
  longer be refreshed.

`factory adapter-test` does not check keepers yet.

## 7. What adapter-test runs

1. Start the adapter; expect `ready`.
2. Turn 1, session A, model A: "remember this code word". Must complete.
   The ids of session A, of turn 2 and of each turn 3 with its session (so
   also in its `abort`) are 128 characters long.
3. `abort` for turn 1, which has ended: must be ignored.
4. Turn 2, session A, model B, new instructions: "what was the code word?"
   Must complete, its first `context` must show model B, and `final_text`
   must contain the word (same process).
5. Turn 3, a new session: as soon as its first `step_start` arrives, `abort`.
   Must end `aborted`; up to 3 tries, each in its own session.
6. Wait 100 ms (the adapter must still run), close stdin: the adapter must
   exit 0.
7. Start the adapter again with the same `FACTORY_SESSION_DIR` and a new,
   empty `FACTORY_WORKSPACE` and `FACTORY_BLOB_DIR`.
8. Turn 4, session A: "what was the code word?" `final_text` must contain it.
9. Turn 5, new session C, same question: `final_text` must not contain it.
10. Wait 100 ms, close stdin: the adapter must exit 0.

Turns 1, 2, 4 and 5 must end `completed` with at least one step
(`turn.completed`): a harness that fails every turn does not pass. The code
word is matched ignoring case and anything but letters and digits.

With a real model, pass two models it accepts with `-model-a` and `-model-b`;
the turns cost a few requests. The recall turns then depend on the model
answering; a model that evades the question in session C hides a leak, so the
fake adapter in this package is the deterministic check of the checker itself.
