# 설계 문서

Kiln Architect 가 확정한 설계를 그대로 옮긴 사본이다. 초안은 Shared 폴더의 `factory-arch/factory/` 에서 계속 쓰고, 레포에는 PR 로만 반영한다. 여기서 직접 고치지 않는다.

| 폴더 | 내용 |
|---|---|
| [`2026-11-25-agent-server/`](2026-11-25-agent-server/) | 에이전트 서버 6판: 설계 근거 [`rationale.md`](2026-11-25-agent-server/rationale.md), 모듈 지도와 의존 규칙 [`module-map.md`](2026-11-25-agent-server/module-map.md), 타입·시그니처 스케치 `sketch/`, 사용 예 `examples/`, 적대적 검토 스크립트 `review/` (3판 규칙 모델, 참고용) |
| [`2026-11-25-control-loop/`](2026-11-25-control-loop/) | 제어 루프: 설계 근거 [`rationale.md`](2026-11-25-control-loop/rationale.md) (낡은 `Tell` 절 포함), 스케치 `sketch/`, 상태 모델 `model/` (`python3 -I model/stale.py`) |

`sketch/*.go` 는 컴파일하지 않는 초안이다. 이 폴더의 `go.mod` 때문에 루트의 `go build ./...` 와 `go test ./...` 가 건너뛰고, `scripts/check-fmt.sh` 도 이 폴더는 안 본다.
