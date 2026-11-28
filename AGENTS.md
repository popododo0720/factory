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

## 반복된 실수와 그걸 막는 것

| 규칙 | 막는 것 |
|---|---|
| gateway 에서 러너 연결의 작업(저장, ack, hello, Tell 쓰기)은 `c.do(func() { ... })` 에 바로 넘긴 리터럴 안에서만, 또는 거기서만 불리는 함수에서만 한다. `go`, `do` 인자 평가, 밖으로 나가는 콜백, 메서드 값은 안 된다. 교체된 연결의 작업이 새 연결 작업과 겹치면 안 된다 (리뷰 31-r1, 35-r1, 35-r2, 36-r1) | `internal/archtest` 의 `connWork` (린트), gateway 의 `TestReplacedConnectionStoresFirst`·`StopsFirst` (2·3개 연결이 겹치는 순서) |
| gateway 에서 연결은 `listedConn`·`eachListed` 로만 읽는다. hello 를 쓴 현재 연결만 `Connected` 에 보이고 `Tell` 을 받는다 (리뷰 35-r3, 38-r1) | `internal/archtest` 의 `listedOnly` (린트, `Gateway.conns` 는 `add`·`remove`·`listed`·`listedConn`·`eachListed` 만), gateway 의 `TestListedOnlyAfterHello`·`TestTellBeforeHelloIsDropped` |

## 확인

PR 마다 아래 셋이 통과해야 하고, 그 출력을 PR 본문에 붙인다 (CI 도 같은 것을 돈다).

```
go vet ./...
scripts/check-fmt.sh
go test -count=1 ./...
```
