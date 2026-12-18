# claude adapter

Protocol 1 adapter (`proto/adapter/SPEC.md`) and credential keeper for Claude Code CLI (`claude`).

## Conformance test (offline)

```sh
harness/claude/test/offline.sh /path/to/factory
```

## Mapping

- Runs `claude -p --output-format stream-json --verbose --include-partial-messages --dangerously-skip-permissions --model <model> [--append-system-prompt <instructions>] [--resume <id>] <input>`.
- Stores CLI session history in `FACTORY_SESSION_DIR/claude-config` (`CLAUDE_CONFIG_DIR`) and maps `session_id` in `SessionStore` for deterministic resume/isolation across pod restarts.
- Reads `FACTORY_CREDENTIAL_FILE` fresh on every turn (`access_token` -> `CLAUDE_CODE_OAUTH_TOKEN`, `api_key` -> `ANTHROPIC_API_KEY`).
- `keeper` reads `CLAUDE_CRED_PATH` or `FACTORY_LOGIN_DIR/.credentials.json` (`~/.claude/.credentials.json`) and emits `access_token` + `valid_until` without `refreshToken`.
