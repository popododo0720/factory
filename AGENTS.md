# AGENTS.md

factory: 에이전트 서버(factoryd), CLI, 러너, 헬름 차트.

## 설계

- 기준: [`docs/design/2026-11-25-agent-server/`](docs/design/2026-11-25-agent-server/). 왜 이렇게 했는지는 `rationale.md`, 어느 패키지가 무엇을 하는지는 `module-map.md`, 타입과 시그니처는 `sketch/` 에 있다.
- 코드는 스케치대로 만들고, 다르게 만든 곳은 PR 본문에 적는다.
- 설계를 바꿔야 하면 `docs/design/` 변경을 별도 PR 로 반영한다.

## 의존 규칙 (`module-map.md`)

- `internal/domain` 과 `proto/adapter` 는 표준 라이브러리만 import 한다.
- Kubernetes 클라이언트는 `internal/compute` 만 import 한다.
- `harness/` 에는 Go 코드를 두지 않는다. 플러그인은 `proto/adapter/SPEC.md` 와 `schema/` 만 보고 만든다.
- `cmd/factory` (CLI) 는 `internal/*` 를 import 하지 않는다. 공개 패키지(`proto/api`, `proto/adapter`)와, 답을 읽는 표준 라이브러리 잎 `internal/jsonin` 만 쓴다.
- 하네스 이름으로 분기하지 않는다 (`if harness == "pi"` 금지).

다섯 줄 모두 `internal/archtest` 테스트가 검사한다.

## 확인

PR 마다 아래 넷이 통과해야 하고, 그 출력을 PR 본문에 붙인다 (CI 도 같은 것을 돈다).

```
go vet ./...
scripts/check-fmt.sh
scripts/check-no-env.sh
scripts/go-test.sh
```

테스트는 `scripts/go-test.sh` 로만 돈다 (`-tags=` 와 패키지 인자만 허용, `internal/fvrun` 아래 실행, Linux 전용).

사용자에게 보이는 동작(API, 스트림, 중단, 페어링, 재시작, 어댑터 규격)을 바꿨으면 [`.claude/skills/verify-factory/`](.claude/skills/verify-factory/SKILL.md) 로 진짜 프로세스를 띄워 증명한다. 어느 변경을 어느 e2e 시나리오와 여정으로 보는지는 그 `features/README.md` 의 표에 있다.

## 되풀이된 실수와 가드레일 이력

리뷰 #27~#173에서 쌓인 세부 규칙과 근거 표는 [`docs/design/guardrails-history.md`](docs/design/guardrails-history.md) 에 보관한다. 각 규칙은 이미 `internal/archtest`, `scripts/go-test.sh`, 패키지 테스트, `selftest` 가 강제한다.
