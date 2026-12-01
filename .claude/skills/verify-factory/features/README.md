# factory 검증 지도

이 디렉터리는 factory 의 사용자 동작을 증명하는 원본이다. 바꾼 곳을 아래 표에서 찾고, 그 줄의 e2e 시나리오를 돌리고, 사람 눈으로 볼 필요가 있으면 그 feature 파일의 여정을 `fv` 로 돈다.

## 무엇을 바꾸면 무엇으로 증명하나

e2e 는 `go test -count=1 -run 'TestE10|TestE11' ./e2e` 처럼 이름으로 고른다. 표의 feature id 는 아래 파일의 `Sub-features` id 다.

| 바꾼 곳 | e2e 시나리오 | fv 여정 (feature id) |
|---|---|---|
| `internal/api/devices.go`, 페어링 (`cmd/factoryd` 의 `pair`) | E9, E7, E8 | `pair-code`, `pair-once`, `device-revoke`, `pod-token` |
| `internal/api/agents.go` 바꾸기 (`UpdateAgent`, `agentPatchFrom`), `store.UpdateAgent` | E15, E17 | `change-model`, `change-same`, `change-next-turn`, `change-while-running`, `change-refusals` |
| `internal/api/records.go` (`GET /api/v1/records`, `AgentSet`), `store.EventFilter.Agents` | E18 | `records-all`, `records-agent`, `records-types`, `records-empty-page`, `records-refusals` |
| `store.AppendAdapterEvents` 의 `contextChange`, `sessions.context_event` (마이그레이션 7) | E16 | `change-context` |
| `internal/api/turns.go` 보내기·key | E1, E2, E4 | `turns-send`, `turns-key`, `turns-session` |
| `internal/api/turns.go` 중단 (`Service.Abort`) | E10, E11 | `abort-running`, `abort-queued`, `abort-never-received`, `abort-twice`, `abort-human-only` |
| `internal/api/streams.go` 턴 스트림·Follow·Last-Event-ID | E1, E3, E5, E7 | `turns-stream`, `turns-resume`, `follow-turn`, `follow-from-now`, `follow-resume`, `device-revoke` |
| `internal/api/http.go` 라우트·인증 (`domain/authz.go`) | E8, E7 + 해당 기능 | `pod-token`, `device-revoke` |
| `internal/gateway/gateway.go` 러너 연결·hello·저장·교체 | E1, E6, E12, E14 | `turns-stream`, `server-restart`, `runner-restart`, `runner-other-spool` |
| `internal/gateway/gateway.go` 저장 전 줄 검사(`CheckLine`) | 없음: `TestRecord` (`go test ./internal/gateway`). E13 과 `adapter-bad-line` 의 잘못된 줄은 러너가 거르고 게이트웨이는 유효한 `turn_end` 만 받는다 | 없음 |
| `internal/gateway/blobs.go`, `internal/blobfile` | 없음 (e2e 는 blob 을 안 봄) | `turns-blob` |
| `internal/control/control.go` 루프 (Tell run/stop) | E2, E10, E11, E12 | `turns-session`, `abort-running`, `abort-queued`, `abort-never-received`, `runner-restart` |
| `internal/control/control.go` 기한 (중단 기한, 연결 잃은 run) | 없음: `TestAbortGrace`, `TestAbortGraceLosesToTurnEnd`, `TestLostRunEnds` (`go test ./internal/control`) | 없음 (기다림이 김) |
| `internal/runner/*` (spool, link, 어댑터 프로세스, blob 올리기) | E6, E11, E12, E13, E14 | `server-restart`, `runner-restart`, `runner-other-spool`, `adapter-bad-line`, `turns-blob` |
| `internal/store/*` | e2e 전부 (저장 없이 되는 시나리오 없음) | 바뀐 테이블을 쓰는 feature |
| `cmd/factoryd` serve (`fd:N`, 종료, `--config`, `--blob-dir`) | E6 (재시작·SIGTERM) + 전부 (띄우기) | `server-restart`, `server-sigterm` |
| 서버 이미지 (`build/factoryd.Dockerfile`, `.dockerignore`, `.github/workflows/image.yml`) | 없음: 이미지를 띄우는 것은 `build/image-test.sh IMAGE` (docker 필요; CI `image` 워크플로가 두 번 빌드해 digest 를 비교한 뒤 돈다). 안의 바이너리는 위 `serve`·`pair` 줄과 같다 | 없음 (`fv` 는 checkout 에서 빌드한 바이너리를 띄운다) |
| `cmd/factoryd` pod-run | E8, E12, E14 + 전부, 옛 run 의 `pod_stopped/replaced` 는 `TestPodRun` | `runner-replace` |
| `cmd/factory-runner` (환경, exit 코드) | E12, E14 | `runner-restart`, `runner-other-spool` |
| `proto/adapter` 규격·적합성 검사, `fakeadapter`, 러너의 줄 거르기 | E13 (+ `go test ./proto/adapter`) | `adapter-test`, `adapter-bad-line` |
| `internal/compute`, `internal/control` 의 파드 걸음, `cmd/factoryd` 의 `cluster`, 차트의 에이전트 부분 | 없음: `go test ./internal/compute ./internal/control ./cmd/factoryd` 와 kind 의 `stage3 kind` (CI `stage3` 잡) | `stage3-always-up`, `stage3-pod-deleted`, `stage3-always-limit` ([stage3.md](stage3.md)) |
| `cmd/factory` (CLI: connect, device, agent, ask, log, abort, 신호, 종료 코드, 연결 파일) | 없음 (`go test ./cmd/factory`) | `cli-connect`, `cli-devices`, `cli-agents`, `cli-ask`, `cli-log`, `cli-abort`, `cli-signals`, `cli-exit-codes` |
| `cmd/factory` audit (`audit.go`, `resolveAgent`) | `TestE16AuditThroughTheCLI` (+ `go test ./cmd/factory`) | `cli-audit` |
| 단계 2 줄 전체를 CLI 로 (connect·기기·해지·대화·기록 대조·모델·지시문·audit 이 한 사람의 길로 이어지는지): `cmd/factory`, 서버의 기기 해지·대화·에이전트 바꾸기 중 어느 것을 바꿔도 | 각 줄의 시나리오 (E1, E2, E6, E7, E15, E16) + `TestE16AuditThroughTheCLI` | `stage2-connect`, `stage2-revoke`, `stage2-conversation`, `stage2-log`, `stage2-model`, `stage2-instructions-audit` |
| `cmd/factory adapter-test` | E13 (+ `go test ./cmd/factory`) | `adapter-test` |
| `proto/api` 타입·`openapi.yaml` | 쓰는 기능의 시나리오 | 그 기능 |
| `charts/factory`, `internal/deploycheck` (단계 0) | 없음: `go test ./internal/deploycheck` 와 `stage0 render` (클러스터 없이, 환경 파일은 레포 밖), 클러스터에서 `stage0 cluster` | `stage0-render`, `stage0-kata`, `stage0-install`, `stage0-runner-closed`, `stage0-no-cluster` |

- 표에 없는 곳(`internal/domain` 만의 계산, `towire`, `jsonin`)은 단위 테스트가 원본이다. 사용자에게 보이는 동작이 바뀌었으면 위 줄 중 그 동작의 줄을 따른다.
- 이 지도에 없는 사용자 길: 진짜 pi 하네스(`harness/pi`, Node, `test/offline.sh`), `-race`. 이 스킬로는 증명되지 않는다고 적어라. 클러스터 위의 서버(단계 0)는 `fv` 가 아니라 `stage0` 이 본다: [stage0.md](stage0.md). 서버가 띄우는 에이전트 파드(단계 3)는 kind 에서 `stage3` 이 본다: [stage3.md](stage3.md).

## 기본 전제

- `out=$(.claude/skills/verify-factory/fv up) && eval "$out"` 로 이 checkout 에서 빌드해 띄운 run 하나. 빈 DB, 기기 `verify` 페어링됨.
- `fv=.claude/skills/verify-factory/fv`, `$fv doctor` 가 exit 0.
- 에이전트는 여정마다 `ag=$($fv spawn NAME)` 로 새로. 다른 여정이 쓰던 에이전트는 큐에 턴이 남았을 수 있다.
- 이 run 이 띄우지 않은 factoryd 에는 붙지 않는다.

## 몰기 규칙

- 명령은 글자 그대로. 턴 id 는 `jq -r .id` 로 받는다.
- 상태 단정은 두 번째 보기로: 끝난 턴은 `fv wait` 의 outcome 과 `fv stream` 의 `turn_end`·`turn_state done` 둘 다.
- 시간 단정(중단이 스텝을 안 기다림 등)은 `-step-wait` 를 길게 줘서 차이를 크게 만든 뒤 잰다.
- 망가뜨린 것(서버, 러너)은 여정 끝에 원래대로 띄워 두거나 `down` 한다.

## 증명과 건너뜀 보고

- 증거: `$FV_DIR/evidence/transcript.md`, `$FV_DIR/evidence/streams/*.sse`, `$FV_DIR/logs/*.log`. `down` 뒤에도 남는다.
- 보고마다 feature id, 쓴 진입점(API 호출, 운영자 명령), run 디렉터리를 적는다.
- 못 간 길은 시도한 명령과 못 맞춘 전제를 적는다. 다른 길로 돈 것을 그 길로 돈 것처럼 적지 않는다.

## Features

- [페어링과 기기](pairing-devices.md): 코드 받기, 한 번만 쓰기, 해지, 파드 토큰의 한계.
- [메시지와 턴 스트림](turns-ask.md): 보내기, 스트림, 대화 잇기, key, Last-Event-ID 로 잇기, blob.
- [Follow](follow.md): 다른 기기에서 보기, 잇기, 해지 알림.
- [턴 중단](turns-abort.md): 도는 턴, 러너가 받기 전 턴.
- [기록 읽기](records.md): 끝까지 한 쪽씩, 에이전트·하위·종류로 거르기, 빈 쪽.
- [에이전트 바꾸기](agent-change.md): 모델·지시문 PATCH, 같은 값, 다음 턴, 도는 턴, `context_change`, 거절.
- [재시작](restarts.md): 서버 죽였다 살리기, SIGTERM, 러너 재시작, 다른 스풀, 새 pod run.
- [factory CLI](cli.md): connect, device pair·ls·revoke, audit, 종료 코드.
- [단계 2 줄을 CLI 로](stage2.md): 설계 §10 단계 2 의 확인 항목을 `factory` 바이너리로 한 여정에서 순서대로.
- [어댑터 규격](adapter-protocol.md): `factory adapter-test`, 규격을 깬 어댑터.
- [단계 0](stage0.md): 클러스터 위의 서버. 차트 렌더 규칙(클러스터 없이)과 클러스터의 확인 4개, `stage0` 로.
- [단계 3](stage3.md): 서버가 띄우고 내리는 에이전트 파드. kind 에서 `stage3 kind` 로.
