# AGENTS.md

factory: 에이전트 서버(factoryd), CLI, 러너, 헬름 차트.

## 설계

- 기준: [`docs/design/2026-11-25-agent-server/`](docs/design/2026-11-25-agent-server/). 왜 이렇게 했는지는 `rationale.md`, 어느 패키지가 무엇을 하는지는 `module-map.md`, 타입과 시그니처는 `sketch/` 에 있다.
- 코드는 스케치대로 만들고, 다르게 만든 곳은 PR 본문에 적는다.
- 설계를 바꿔야 하면 Kiln Architect 가 Shared 에서 초안을 고치고, 그 결과를 PR 로 `docs/design/` 에 반영한다. 여기서 직접 고치지 않는다.

## 의존 규칙 (`module-map.md`)

- `internal/domain` 과 `proto/adapter` 는 표준 라이브러리만 import 한다.
- Kubernetes 클라이언트는 `internal/compute` 만 import 한다.
- `harness/` 에는 Go 코드를 두지 않는다. 플러그인은 `proto/adapter/SPEC.md` 와 `schema/` 만 보고 만든다.
- `cmd/factory` (CLI) 는 `internal/*` 를 import 하지 않는다. 공개 패키지(`proto/api`, `proto/adapter`)만 쓴다.
- 하네스 이름으로 분기하지 않는다 (`if harness == "pi"` 금지).

PR #6 이 merge 되면 CLI 줄을 뺀 넷은 `internal/archtest` 테스트가 검사한다. 그 전에는 리뷰에서 본다.

## 확인

PR 마다 아래 셋이 통과해야 하고, 그 출력을 PR 본문에 붙인다 (CI 도 같은 것을 돈다).

```
go vet ./...
scripts/check-fmt.sh
go test -count=1 ./...
```

사용자에게 보이는 동작(API, 스트림, 중단, 페어링, 재시작, 어댑터 규격)을 바꿨으면 [`.claude/skills/verify-factory/`](.claude/skills/verify-factory/SKILL.md) 로 진짜 프로세스를 띄워 증명한다. 어느 변경을 어느 e2e 시나리오와 여정으로 보는지는 그 `features/README.md` 의 표에 있다.

## 되풀이된 실수와 막는 곳

| 규칙 | 막는 것 |
|---|---|
| 다른 읽기로 얻은 집합(에이전트 목록 등)으로 기록을 거를 때, 그 집합을 읽은 순간의 최신 기록 id 를 넘어 읽지 않는다. 넘으면 커서가 걸러진 기록을 지나쳐 영영 못 본다 | `store.AgentSet`: 집합과 id 를 한 트랜잭션에서 읽고, 필드가 숨어 있어 store 밖에서는 id 없는 집합을 못 만든다. `EventsAfter` 가 그 id 를 상한으로 쓴다. `TestAgentSet`, `TestRecordsChildMadeWhileReading` |
