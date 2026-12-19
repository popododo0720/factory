# codex adapter

Protocol 1 adapter (`proto/adapter/SPEC.md`) and credential keeper for Codex CLI (`codex`).

## Conformance test (offline)

```sh
harness/codex/test/offline.sh /path/to/factory
```

## Mapping

- Fresh session: `codex exec --json --skip-git-repo-check --dangerously-bypass-approvals-and-sandbox --model <model> -c cli_auth_credentials_store=file -C <workspace> [-c developer_instructions="..."] -` (prompt via stdin).
- Resumed session: `codex exec resume --json --skip-git-repo-check --dangerously-bypass-approvals-and-sandbox --model <model> -c cli_auth_credentials_store=file [-c developer_instructions="..."] <thread_id> -`.
- Stores CLI state under `FACTORY_SESSION_DIR/codex-home` (`CODEX_HOME`). When `FACTORY_CREDENTIAL_FILE` provides an OAuth `access_token`, writes ephemeral `CODEX_HOME/auth.json` (`0600`) with non-refresh fields and `refresh_token: ""` for the turn and removes it in `finally`.
- `keeper` reads `CODEX_AUTH_PATH` or `FACTORY_LOGIN_DIR/auth.json` (`~/.codex/auth.json`), forwarding non-refresh OAuth fields (`id_token`, `account_id`, `login_owner_id`, `oauth_provenance`, `auth_mode`, `last_refresh`) without ever emitting `refresh_token`.
