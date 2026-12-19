# omo / agy adapters

Protocol 1 adapters (`proto/adapter/SPEC.md`) and credential keeper for OpenCode (`opencode`) and Antigravity (`antigravity` / `agy`).

## Conformance tests (offline)

```sh
harness/omo/test/offline.sh /path/to/factory
```

## Mapping

- `adapter` (`opencode`): runs `opencode run --format json --auto --thinking --model <model> [--session <id>] <prompt>`, storing state under `FACTORY_SESSION_DIR/opencode-data` (`XDG_DATA_HOME`) and `FACTORY_SESSION_DIR/opencode-config` (`XDG_CONFIG_HOME`).
- `adapter-agy` (`antigravity`): runs `antigravity --output-format stream-json --dangerously-skip-permissions --no-server --model <model> [--conversation <id>] --print <prompt>`, storing state under `FACTORY_SESSION_DIR/agy-home` (`AGY_HOME`).
- `keeper`: reads `OMO_AUTH_PATH` or `FACTORY_LOGIN_DIR/auth.json` without emitting `refresh_token` / `refreshToken`.
