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

When stdin closes, the adapter exits with status 0 (`process.exit`). It must
not exit before that (`process.exit`).

`factory adapter-test` sets `FACTORY_AGENT_*`, `FACTORY_WORKSPACE`,
`FACTORY_SESSION_DIR` and `FACTORY_BLOB_DIR` to temporary directories and
leaves `FACTORY_SERVER_URL` and `FACTORY_TOKEN` unset. Pass anything else the
harness needs, such as `FACTORY_CREDENTIAL_FILE`, with `-env KEY=VALUE`.

## 2. Lines

Every line on stdout is exactly one JSON object followed by `\n`
(`line.json`). Every object has a string `type` from section 4
(`event.type`). A line carries only the fields listed for its type, with the
listed JSON types, and every required field with a non-empty value
(`event.fields`). [`schema/event.schema.json`](schema/event.schema.json) is
the same table in JSON Schema.

The adapter does **not** timestamp lines. The runner stamps each line when it
reads it.

Commands from the runner may gain fields in later versions; the adapter
ignores fields it does not know. Events may not carry unknown fields.

## 3. Commands (runner → adapter)

[`schema/command.schema.json`](schema/command.schema.json)

```json
{"type":"turn","turn_id":"t_41","session_id":"s_7","input":"fix issue 12","model":"claude-sonnet-5-5","instructions":"You are lead..."}
{"type":"abort","turn_id":"t_41"}
```

- `turn`: run one turn. `model` and `instructions` are the agent's settings
  **as configured now**; use them for this turn, even if the previous turn had
  others.
- `abort`: stop the running turn with this `turn_id`. It ends with outcome
  `aborted`. An abort for a turn that is not running is ignored: no output.

The runner sends at most one turn at a time and waits for its `turn_end`
before sending the next.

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
| `ready.protocol` | `ready` announces `"protocol": 1`. |
| `ready.once` | `ready` is printed once. |
| `turn.id` | Every other line carries the `turn_id` of the running turn. Nothing is printed between turns. |
| `turn.end` | Every turn gets **exactly one** `turn_end`, within the turn timeout. |
| `turn.completed` | The scripted turns of `adapter-test` (section 7) that are not aborted end `completed`. |
| `turn.outcome` | `outcome` is one of `completed`, `aborted`, `failed`, `limited`, `auth_required`. `failed` carries an `error`. `retry_after_s` only with `limited`. |
| `context.first` | A turn sends `context` before its first `step_start`, and again whenever system prompt, tools or model change mid-turn (between steps). A harness that cannot read its own system prompt sends what it can and leaves the rest empty. Not required in an aborted turn. |
| `context.model` | `context.model` is the model the turn asked for. |
| `context.instructions` | A non-empty `context.system_prompt` contains the turn's `instructions`. |
| `step.order` | Steps count 1, 2, 3, ... within a turn and do not nest. `delta`, `tool_start` and `step_end` name the open step. A turn that is not aborted ends with no step open. |
| `tool.pair` | Each `call_id` starts once and gets one `tool_end`, before its step ends. `parent_call_id` names a running call. |
| `blob.file` | Large content is a blob reference to a file that exists (section 5). |
| `session.resume` | A `session_id` seen before continues that conversation, also after the adapter process restarts. Keep the state in `FACTORY_SESSION_DIR`. |
| `session.isolated` | A new `session_id` starts a new conversation that knows nothing of the others. |
| `abort.outcome` | After `abort`, the running turn ends promptly with outcome `aborted`. |
| `process.exit` | The adapter keeps running until stdin closes, then exits with status 0. |

Outcomes:

- `completed`: the turn finished normally.
- `aborted`: an `abort` stopped it.
- `failed`: anything else went wrong; say what in `error`.
- `limited`: a subscription or rate limit was reached. `retry_after_s` when the
  harness knows it.
- `auth_required`: report it only after re-reading `FACTORY_CREDENTIAL_FILE`
  and finding it missing, expired, or rejected by the provider.

## 5. Large content

Never put image or file bytes into an event. Write the file into
`FACTORY_BLOB_DIR` and put this object where the content would go, anywhere
inside `args` or `result`:

```json
{"blob_file": "shot-0012.png", "media_type": "image/png"}
```

`blob_file` is a plain file name (no directories) of a file that exists in
`FACTORY_BLOB_DIR` when the line is printed, and `media_type` is set. The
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
3. `abort` for turn 1, which has ended: must be ignored.
4. Turn 2, session A, model B and new instructions. Must complete, and its
   `context` must show model B.
5. Turn 3, session B, followed at once by `abort`: must end `aborted`.
6. Close stdin: the adapter must exit 0.
7. Start the adapter again with the same directories.
8. Turn 4, session A: "what was the code word?" `final_text` must contain it.
9. Turn 5, new session C, same question: `final_text` must not contain it.
10. Close stdin: the adapter must exit 0.

Turns 1, 2, 4 and 5 must end `completed` (`turn.completed`): a harness that
fails every turn does not pass. With a real model, pass two models it accepts
with `-model-a` and `-model-b`; the turns cost a few requests.
