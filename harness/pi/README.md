# pi adapter

The factory adapter for [pi](https://www.npmjs.com/package/@earendil-works/pi-coding-agent)
(pinned to 1.6.0). It speaks adapter protocol 1 ([`proto/adapter/SPEC.md`](../../proto/adapter/SPEC.md))
on stdin/stdout and drives pi in-process through its SDK, which exposes the
system prompt, tools and model that pi's RPC mode does not.

Built from the spec and JSON Schema only: no Go code, nothing from `internal/`.

```
npm ci
factory adapter-test -- harness/pi/adapter
```

## How it maps

| protocol | pi |
|---|---|
| `turn` | a fresh `AgentSession` on the session file of `session_id`, with the turn's `model`, then `prompt(input)` |
| `instructions` | appended to pi's system prompt (`appendSystemPrompt`), so they appear verbatim in `context.system_prompt` |
| `session_id` | one pi session file in `FACTORY_SESSION_DIR/pi/<sha256(session_id)>/`, reopened with the current workspace as cwd |
| `context` | `session.systemPrompt`, the active tools (name, description, parameters) and the model, before a step whenever they changed |
| step | one assistant message: `step_start` on its `message_start`, `step_end` on pi's `turn_end` (after its tool calls) |
| `delta` | `text_delta` → `text`, `thinking_delta` → `reasoning` |
| `tool_start` / `tool_end` | `tool_execution_start` / `_end`; images in results become blob files |
| `note` | `compaction_*` → `compaction`, `auto_retry_start` → `retry` |
| `abort` | `session.abort()` |

`model` is `provider/id` as pi names it (`anthropic/claude-sonnet-5-5`); an id
may contain more slashes (`openrouter/anthropic/...`).

## Credentials

- With `FACTORY_CREDENTIAL_FILE`: the file holds the keeper's credential,
  `{"access_token": "..."}`. It is read again for every model request and used
  as the key of the request's provider. Nothing is written back. pi accepts a
  Claude subscription bearer token this way (checked against the real API).
- Without it: pi's own auth applies, i.e. provider keys in the environment
  (granted secrets such as `ANTHROPIC_API_KEY`) or `auth.json` in the pi
  agent dir (`PI_CODING_AGENT_DIR`, default `~/.pi/agent`).

`limited` and `auth_required` are recognised from the provider error text
(`src/translate.ts`, `classifyError`); pi has no typed errors for them.

## Tests

- `npm run check`: typecheck.
- `npm test`: unit tests of the pure mapping.
- `npm run conformance -- <factory binary>` (`test/offline.sh`): the full
  `adapter-test` against real pi and a scripted OpenAI-compatible endpoint
  (`test/fake-llm.mjs`), no login needed. The endpoint answers from the
  messages pi sends it, so recall passes only when pi really resent the
  conversation, and it calls a tool so tool events are exercised.
- With a real model:
  `factory adapter-test -model-a anthropic/claude-haiku-5-5 -model-b anthropic/claude-sonnet-5-5 -env FACTORY_CREDENTIAL_FILE=<file> -- harness/pi/adapter`
