# 제어 루프 (L): 턴을 러너에 보내고 끝내기

상태: 초안 2판 (2026-11-25, Kiln Architect). 기준: factory main `e6b0a1f` (#24 까지).
sketch: [store_turns.go](sketch/store_turns.go), [control.go](sketch/control.go), [gateway.go](sketch/gateway.go), [runnerwire.go](sketch/runnerwire.go), [towire.go](sketch/towire.go).
확인 도구: [model/sync.py](model/sync.py) (프로토콜 모델), [model/stale.py](model/stale.py) (루프 한 바퀴를 네 걸음으로 나눈 같은 모델, 2026-11-28), [model/schema_check.py](model/schema_check.py) (스키마 추가분).

1판은 "abort 는 서버가 Running 턴을 바로 끝낸다"였다. 반대 검토에서 그 한 줄이 문제 넷을 만들어서(아래 "반대 검토") 땜질하지 않고 다시 그렸다.

## 핵심 규칙 하나

> **Queued 턴은 서버가 끝낸다. Running 턴은 그 러너의 `turn_end` 나 그 pod run 의 종료, 둘 중 하나로만 끝난다.**

여기서 따라 나오는 것: 서버가 끝낸 턴을 러너가 돌리는 일이 없다. 턴의 `turn_state` done 뒤에 그 턴의 어댑터 기록이 더 오지 않는다. 한 에이전트에서 두 턴이 겹쳐 돌지 않는다.

## 쓰는 쪽 모습

```go
// cmd/factoryd serve
var loop *control.Loop
svc := api.New(st, rules, nil, nil)
st.AfterCommit(func() { svc.Wake(); loop.Wake() }) // 2026-11-26 변경: B 설계(../2026-11-26-send-stream)의 commit 뒤 알림을 같이 쓴다. api 는 wake 를 안 받는다
gw := gateway.New(st, podAuth(svc), func() { loop.Wake() }) // 연결·끊김만
loop = control.New(st, gw, svc, control.Config{Limits: limits})
go loop.Run(ctx)
```

한 턴이 지나가는 길:

```
Send            → store.CreateTurn          : Queued  + turn_input, turn_state        (B)
루프 한 바퀴     → store.Schedule            : Running + turn_state                    (한 쓰기 트랜잭션)
                → gw.Tell(run, turn T)      : 러너가 어댑터에 넘김
러너 → turn_end → store.AppendAdapterEvents : 기록 저장 + Done + turn_state            (한 트랜잭션)
루프 한 바퀴     → 다음 대기 턴
```

중단:

```
Abort (Queued)  → store.AbortTurn           : Done{Aborted} + turn_abort, turn_state
Abort (Running) → store.AbortTurn           : abort_at 표시 + turn_abort. 상태는 그대로
루프 한 바퀴     → gw.Tell(run, stop T)
러너 → turn_end → 위와 같은 길로 끝남 (보통 aborted)
2분 뒤에도 Running → 다음 바퀴가 EndPodRun : pod run 종료 + 턴 Done{Aborted}
```

## 후보

**A. store 가 단계를 통째로 적용한다 (선택).** store 는 "일정 한 단계", "어댑터 기록 저장", "턴 중단", "pod run 종료" 같은 단계 메서드만 내보낸다. 각 메서드가 한 트랜잭션이고, 그 안에서 순수 domain 함수를 부르고 행과 기록을 같이 쓴다. 루프 패키지는 얇다.

**B. 엔진 패키지가 전이를 갖고, store 는 범용 트랜잭션과 행 단위 연산을 내보낸다.** 졌다: "상태 변경에는 늘 `turn_state` 기록이 따른다"가 엔진의 규율에만 달린다. store 가 `UpdateTurnState(tx, …)` 를 내보내는 순간 기록 없이 상태를 바꾸는 길이 열리고, gateway 는 어댑터 기록을 넣을 때 store 대신 엔진을 불러야 해서 #21 의 경계가 바뀐다.

**C. 기록을 뒤따라 읽는 반응기.** `turn_end` 는 저장만 하고, 따로 도는 반응기가 커서를 들고 읽어 턴을 끝낸다. 졌다: 커서 테이블이 하나 더 생기고 "기록은 있는데 턴은 아직 running"인 구간이 정상 상태가 된다.

A 는 설계 원문과도 같다: sketch/server.go 의 `Store` 가 "모든 상태 변경은 서버 기록을 같은 트랜잭션에 쓴다", "`AppendAdapterEvents` 는 뒤따르는 파생 기록도 쓴다"고 적고 있다.

## Forge Lead 질문 넷

### 1. 턴 상태를 바꾸는 유일한 쓰기 경로

`internal/store` 의 비공개 함수 `setTurnState(tx, turn, to, now)` 하나. 행과 `turn_state` 기록을 호출한 트랜잭션 안에서 같이 쓴다. 밖으로 나가는 것은 이 함수를 쓰는 단계 메서드 다섯뿐이다.

| 단계 | 부르는 쪽 | 바꾸는 것 |
|---|---|---|
| `CreateTurn` (B) | `api.Send` | 새 턴 Queued |
| `Schedule` | 루프 | Queued → Running / Queued(사유) / Done(Failed) |
| `AppendAdapterEvents` | gateway | Running → Done. `turn_end` 기록과 한 트랜잭션 |
| `AbortTurn` | `api.Abort` | Queued → Done(Aborted). Running 은 표시만 |
| `EndPodRun` | `api` (루프의 기한, `factoryd pod-run`, 뒤에는 compute) | 그 에이전트의 Running → Done(Aborted 또는 Failed) |

스키마가 같이 막는 것: 에이전트당 Running 턴 하나(고유 인덱스), Done 은 안 바뀜(트리거), 턴은 안 지워짐(트리거). store 가 쓰는 보통 `INSERT`·`UPDATE` 에 대해 성립한다. `INSERT OR REPLACE` 는 이 셋을 돌아가므로 store 가 쓰지 않는다 (events 가 #16 전에 그랬던 것과 같은 구멍).

`turn_state` payload 는 store 가 트랜잭션 안에서 정한 상태라 store 만 만들 수 있다. 그 변환이 `internal/api` 에 있으면 store 가 못 쓴다(api 가 store 를 import). 그래서 **domain → 전송 타입 변환을 잎 패키지 `internal/towire` 로 꺼낸다.** 들어오는 요청의 검사(전송 → domain)는 `internal/api` 에 그대로 둔다. 요청 문맥이 든 payload(`turn_abort` 의 누가·왜, `pod_stopped` 의 사유)는 지금처럼 부르는 쪽이 넘긴다.

### 2. Schedule 계획을 누가 어떤 트랜잭션으로 적용하나

`internal/control` 의 루프 goroutine 하나. 바퀴는 겹치지 않는다.

**스냅샷 읽기, `domain.Schedule`, 적용이 쓰기 트랜잭션 하나다**: `store.Schedule(ctx, now, decide)`. store 가 스냅샷을 읽어 `decide` 에 넘기고, `decide` 는 연결 여부(gateway)와 한도(설정)를 채워 `domain.Schedule` 을 부르고, store 가 돌아온 계획의 턴 부분을 적용한다. 계획이 적용 시점의 상태보다 낡을 수 없다. 1판은 읽기와 쓰기를 따로 했는데, 그 사이에 pod run 이 시작되면 "파드를 띄울 수 없음"으로 턴을 실패시키는 낡은 계획이 그대로 적용됐다(실패는 되돌릴 수 없다). `decide` 는 기기 쪽 payload 함수와 같은 약속이다: store 를 부르지 않는다. 순수 함수 하나라 SQLite 연결 하나를 오래 잡지 않는다.

DB 쓰기와 러너 전송은 한 트랜잭션이 될 수 없다. 순서는 **DB 먼저, 전송 나중**이고, 전송은 명령이 아니라 **상태 알림**이다.

| DB 에서 그 pod run 의 상태 | 연결에 알리는 것 |
|---|---|
| Running 턴 T, 중단 요청 없음 | `turn T` |
| Running 턴 T, 중단 요청 있음 | `stop T` |
| Running 턴 없음 | 아무것도 |

연결마다 마지막으로 알린 것을 기억해 같은 것은 다시 안 보내고, 새 연결은 아무것도 못 들은 것으로 친다. 러너에 `turn`·`stop` 을 보내는 것은 루프뿐이다 (`api.Abort` 는 DB 만 바꾸고 루프를 깨운다).

계획의 나머지: `StartKeepers`, `EndCooling`, `Deliver`, `DeleteDone`, `CancelApprovals` 는 비어 있어야 하고 아니면 오류다 (로그인·승인·일회용 에이전트가 아직 없다). `StartPods`·`StopPods` 는 일부러 손대지 않는다: 단계 2 에서는 사람이 `factoryd pod-run` 으로 파드를 띄우고, 그동안 턴은 `pod_starting` 으로 기다린다.

`factoryd pod-run` 은 같은 DB 를 여는 다른 프로세스라 serve 프로세스를 깨울 수 없다. 루프의 몇 초 주기 바퀴가 그걸 본다. 주기는 안전망만이 아니다.

### 3. 서버 재시작 때 진행 중 턴

**따로 하는 복구가 없다.** 메모리에만 있는 것은 "연결마다 마지막으로 알린 것"과 "run 을 마지막으로 연결된 채 본 때"이고, 둘 다 빈 채로 시작하는 게 맞다.

- Running 턴은 DB 에 Running 으로 남는다. 러너는 서버 없이 턴을 계속 돌리고 기록을 스풀에 쌓는다.
- 러너가 다시 붙으면 루프가 `turn T` 를 다시 알린다. 러너는 이미 받은 턴이라 무시한다 (R1).
- 스풀이 다시 오고, `turn_end` 가 저장되는 트랜잭션에서 턴이 끝난다.
- Dispatch 를 commit 하고 전송 전에 죽은 경우도 같은 길이다: 다시 알리고, 이번엔 러너가 처음 받는다.
- 중단 요청도 DB(`abort_at`)에 있어서 재시작 뒤 `stop T` 가 다시 간다.

### 4. 러너 연결 끊김과 abort

이 장은 결정과 이유를 적는다. "어느 경우에 어떤 값"의 정확한 목록은 코드와 그 테스트가 원본이고, 여기서는 함수 이름으로 가리킨다. 2026-11-28 에 같은 문단을 리뷰 세 라운드(#38 r3, #39 r1, #43 r1)에 걸쳐 고친 뒤 정한 규칙이다: 목록을 문서에 베낄 때마다 한 경우씩 틀렸다. #45 r1 에서 `Runners.Tell` 주석에 남아 있던 같은 종류의 문장도 지웠다: 그 주석은 무엇을 알리는지만 말하고, 턴이 어떻게 끝나는지는 `domain.OnTurnEnd` 와 `internal/runner` 를 가리킨다.

- **끊김만으로는 DB 가 안 바뀐다.** 러너가 살아 있으면 턴은 끝까지 가고, 다시 붙어서 기록을 낸다.
- **끊긴 채 10분**(`LostAfter`, 서버가 떠 있는 동안만 센다)이면 루프가 그 pod run 을 끝낸다 (`crashed`). 턴은 같은 트랜잭션에서 Failed. 이게 없으면 사라진 파드가 턴과 파드 자리를 영영 잡는다.
- **abort 는 요청이다.** Running 턴은 표시만 되고, 러너가 `stop T` 를 받아 어댑터를 멈추고 낸 `turn_end` 로 끝난다. 러너가 그 턴을 받은 적이 없으면 러너가 `turn_end` 를 직접 써서 낸다 (R2).
- **결과는 턴을 끝낸 것이 정한다 (2026-11-28 에 명시, PR #38 r3. 같은 날 PR #39 r1 로 세 군데를 약하게 고침).** 중단을 요청한 Running 턴의 결과는 `aborted` 로 정해져 있지 않다. 서버가 먼저 저장한 `turn_end` 에 `domain.OnTurnEnd` 를 적용한 값이다.

  | 먼저 저장된 `turn_end` 의 outcome | 턴의 결과 |
  |---|---|
  | `completed`, `aborted`, `failed` | 그대로 |
  | `limited`, `auth_required` | 쥔 로그인이 없으면 Failed. L2 에는 로그인이 없어서 늘 이쪽이다 |
  | 규격에 없는 값 | Failed |
  | (`turn_end` 없이 pod run 이 끝남) | 서버가 정한다: 중단 표시가 있으면 Aborted, 없으면 Failed |

  누가 그 `turn_end` 를 쓰는가가 outcome 을 정한다. 어댑터가 쓰면 어댑터가 적은 값이다. **`stop` 을 받았다는 사실은 결과를 정하지 않는다:** 러너가 어댑터에 abort 를 넘긴 뒤에도 어댑터가 `completed` 를 내면 Completed 다. 러너가 직접 쓰는 `turn_end` 는 `aborted` 아니면 `failed` 고, 어느 쪽인지는 러너 규칙 R2·R3·R4 가 정한다. `stop` 을 받은 턴이라고 늘 `aborted` 는 아니다: 러너가 위반을 알아채서 끝내는 턴은 `stop` 뒤라도 `failed` 다 (R4 가 R3 보다 먼저다, #43 r1). 러너가 무엇을 알아채는지의 원본은 `internal/runner` 의 `fromAdapter` 다. 줄 사이 순서(`context.first`, `step.order`)는 거기서 안 본다. 그런 어댑터의 턴은 러너가 끝내지 않으니 어댑터가 낸 `turn_end` 대로 끝난다 (#45 r1 에서 Quench 가 실제 러너로 확인). 경우의 목록은 여기 다시 적지 않는다. 원본은 `internal/runner` 에서 `agent.end` 를 부르는 곳들이다.

  서버가 `completed` 를 `aborted` 로 바꿔 적지 않는 이유: 일은 실제로 끝났고 답도 있다. 바꿔 적으면 `turn_state` 가 `turn_end` 기록과 어긋난다.

  보장하는 것과 아닌 것:

  | | 보장 | 근거 |
  |---|---|---|
  | 그 턴은 한 번 끝난다 | 예 | 스키마(Done 은 안 바뀜), 모델 |
  | 그 턴의 `turn_end` 는 많아야 하나 | 예 | R3, 모델 |
  | 어댑터가 스스로 끝내지 않아도 끝난다 | 예 | 모델의 최악 경우 검사, 아래 기한 |
  | 결과가 `aborted` 다 | 아니오 | 위 표 |
  | `AbortGrace` 안에 끝난다 | 아니오 | 아래 |
- **abort 뒤 `AbortGrace`(기본 2분)가 지나도 그 턴이 Running 이면, 기한이 지난 뒤 그 run 의 기한 처리가 성공하는 첫 바퀴가 그 pod run 을 끝내고 턴은 Aborted 가 된다.** 기한은 바퀴가 돌 때만 본다. 바퀴는 깨울 때와 3초(`Every`)마다 도니까 보통은 `AbortGrace` 에 3초를 더한 안쪽이다. 기한 처리는 바퀴의 한 단계다 (`control.Tick` 의 단계 2: Running 턴을 읽고 `EndPodRun`). 같은 바퀴의 일정 단계(`Schedule`)가 실패해도 기한 처리는 된다 (#43 r1). 기한 처리가 실패하면 다음 바퀴로 밀리고, 서버가 꺼져 있으면 켜진 뒤다 (`abort_at` 은 DB 에 있어서 꺼져 있던 시간도 센다). 그 바퀴가 끝내기 전에 `turn_end` 가 먼저 저장되면 그쪽이 이기고 run 은 산다. 러너가 끊겨 있든 말을 안 듣든 사용자는 영영 갇히지는 않는다. 대가: 그 파드는 다시 띄워야 한다.
- **pod run 이 끝나면** 그 run 의 기록은 더 안 받는다 (`ErrRunEnded`, 연결을 닫는다).
- **기록 하나에 서버의 답은 셋뿐이다 (2026-11-26 고침, PR #32 r2):** 저장(ack) / 지금은 안 됨(아무것도 안 쓰고 끊음, 러너가 다시 보냄) / 영영 안 됨(그 호출의 트랜잭션에서 pod run 을 끝냄). "거절했는데 run 은 살아 있다"는 없다. 스풀은 한 줄이라 영영 저장 못 할 기록 하나가 뒤의 기록(도는 턴의 `turn_end` 포함)을 전부 막고, `LostAfter` 는 연결 없이 지난 시간을 세는데 그 러너는 계속 다시 붙으니 기한에 기댈 수 없다.
  - store: 새 기록이 그 에이전트의 Running 턴 것이 아니면 "영영 안 됨"이다. 배치에서 그 앞의 새 기록은 저장되고, 그 기록부터는 안 저장되고, run 은 `EndPodRun` 과 같은 코드로 끝난다 (`pod_stopped` 에 사유, 도는 턴은 Failed 또는 중단 요청이 있었으면 Aborted). 결과는 `ErrRunEnded`. `ErrForeignTurn` 은 없앴다.
  - gateway 가 내용 때문에 거절하는 메시지(`decode`, `record()`)도 같은 규칙이다: `EndPodRun` 뒤에 끊는다. 단위 5.
  - 처음 판의 "Running 이 아닌 턴의 `turn_end` 는 저장만 한다"는 버렸다. Done 뒤에 그 턴의 기록이 붙고(#32 r1 block 2), Queued 턴이면 나중에 진짜 `turn_end` 가 하나 더 온다.

앱에 보이는 차이: Running 턴을 중단하면 `turn_abort` 기록이 바로 나오고 `turn_state` done 은 조금 뒤에 나온다 (보통 1초 안. 말을 안 듣는 파드면 `AbortGrace` 2분이 지난 뒤 기한 처리가 되는 첫 바퀴, 바퀴는 3초마다). "중단 중" 표시는 `turn_abort` 로 한다. 끝난 모습은 `turn_state` 의 결과로 그린다: `turn_abort` 가 있는 턴이 `completed` 나 `failed` 로 끝날 수 있다.

## C 가 지켜야 하는 것

러너 (runnerwire.go 의 R1~R4). 서버는 같은 말을 다시 할 수 있다.

- R1. 이 pod run 에서 이미 받은 턴 id 의 `turn` 은 무시. 받은 id 는 스풀과 같이 디스크에 둔다.
- R2. `stop T`: T 가 돌고 있으면 멈춘다(어댑터에 abort, 유예 뒤 kill). T 를 받은 적이 없으면 받은 것으로 적고 `turn_end {aborted}` 를 직접 낸다. T 가 이미 끝났으면 무시.
- R3. 받은 턴마다 `turn_end` 가 정확히 하나 스풀에 들어간다. 어댑터가 `turn_end` 없이 나갔거나 러너가 재시작했으면 러너가 낸다: `stop` 을 받은 턴이면 `aborted`, 아니면 `failed`.
- R4. 어댑터 줄의 `turn_id` 가 도는 턴의 것이 아니면 스풀에 넣지 않고 턴을 `failed` 로 끝낸다. `stop` 을 받은 턴이어도 `failed` 다. 그런 줄이 스풀에 들어가면 서버가 거절해서 그 뒤 기록이 전부 막힌다.

gateway (gateway.go 의 C 블록).

- 연결은 pod run 당 하나, 같은 토큰의 새 연결이 옛 연결을 대체.
- "run 이 끝나면 열린 연결 끊기": 핑 때마다(30초) 토큰을 다시 확인해 끝난 run 이면 닫는다. run 을 끝내는 쪽이 다른 프로세스일 수 있어서 호출로는 못 한다.
- `New` 의 셋째 인자 `wake func()`. C 는 빈 함수를 넘긴다.

## 확인한 것

- **sketch 컴파일**: main `e6b0a1f` 에 임시 패키지로 넣어 `go vet` 통과. 하나 예외: `towire.TurnState` 의 반환 타입 `api.TurnState` 는 B 에서 생기므로 그 줄은 빼고 돌렸다.
- **프로토콜 모델** (`python3 -I model/sync.py [턴 수] [변형]`): 에이전트 하나, pod run 이 차례로 여럿, 연결 끊김·서버 재시작·사용자 중단·러너 재시작·run 종료를 모든 순서로 섞었다. 턴 2개 10102 상태, 3개 52512 상태, 문제 0 (2026-11-28 에 결과 종류를 넣기 전에는 5176, 19240). 본 것: 턴이 두 번 시작되지 않는다, 서버가 끝낸 턴을 러너가 돌리는 상태가 없다, 다른 턴이 도는 중에 `turn` 이 오지 않는다, 한 턴에 `turn_end` 가 둘 생기지 않는다, 끝나지 않는 턴이 없다. 마지막 것은 최악의 경우로 본다: 중단한 턴의 어댑터가 스스로는 끝내지 않는다고 놓고도 프로토콜이 끝낸다. 스스로 끝내는 경우는 탐색에 들어 있고 허용이다: 모델은 중단을 요청한 Running 턴이 `aborted`, `completed`, `failed` 셋 다로 끝날 수 있다고 경로와 함께 찍는다.
- **규칙을 뺀 변형은 깨진다**: `nodedupe`(R1 없음) 턴이 두 번 시작, `noghostend`(R2 의 "받은 적 없으면 직접 냄" 없음) 턴이 안 끝남, `abortatonce`(1판) 서버가 끝낸 턴을 러너가 돌림.
- **스키마** (`python3 -I model/schema_check.py <agents.go>`, SQLite 3.46.1, #24 의 실제 테이블에 추가분을 얹음): 같은 에이전트의 두 번째 running 거절, queued·done 에 중단 표시 거절, done 뒤 변경 거절, 삭제 거절, 조건부 dispatch 와 중단 표시는 두 번 하면 0행.
- **반대 검토** 한 번 (1판 대상, 아래).

- **낡은 `Tell`** (2026-11-28, PR #38 r2 block 때문에 더함. `python3 -I model/stale.py [턴 수] [byrun|byconn]`): `sync.py` 는 "읽고 알리기"가 한 걸음이라 낡은 알림이 없었다. `stale.py` 는 한 바퀴를 Connected 읽기 → Schedule → RunningTurns 읽기 → Tell 넷으로 나누고 그 사이에 모든 것을 끼워 넣는다. 턴 2개 86944 상태, 3개 442431 상태, 문제 0 (결과 종류를 넣기 전에는 44242, 161380). R1 을 뺀 변형(`nodedupe`)은 깨진다. 아래 "낡은 Tell" 절.

확인 못 한 것: 에이전트 여럿, 말을 안 듣는 러너(기한이 처리한다고 설계했지만 모델에 없다), 기한의 시간(모델에 시계가 없다. `AbortGrace`·`LostAfter` 가 언제 끝내는지는 코드와 그 테스트만 본다), `limited` 재대기, SQLite 트랜잭션 끼어들기, `Schedule` 규칙 자체. 2판은 반대 검토를 다시 받지 않았다.

## 반대 검토 (1판) 와 처리

| # | 지적 | 처리 |
|---|---|---|
| 1 | `limited`·`auth_required` 로 다시 대기한 턴은 R1 때문에 같은 run 에서 다시 안 돈다 | 지금은 안 일어난다 (L 은 `OnTurnEnd` 에 `held = nil` 을 넘겨서 재대기가 없다). 로그인 PR 의 선행 조건: `turn` 에 시도 번호 |
| 2 | 사라진 파드가 턴과 자리를 영영 잡는다 | `LostAfter` |
| 3 | 바로 끝내면 `ProjectTurn` 이 깨진다 (done 뒤에 그 턴 기록이 옴) | 핵심 규칙 + `ErrRunEnded` 로 없어짐 |
| 4 | 파드가 `turn_end` 시각으로 `EndedAt`·`LastBusy` 를 고른다 | `turn_state` 기록 시각은 서버 시계. `EndedAt` 은 기록 시각을 [시작, 지금] 으로 자름 |
| 5 | 중단된 파드가 어댑터가 도는데 쉬는 것처럼 보인다 | 핵심 규칙으로 없어짐 |
| 6 | 느린 중단과 다음 턴이 겹칠 때 `stop` 이 어느 턴인지 모른다 | `stop` 에 턴 id |
| 7 | 어댑터가 틀린 `turn_id` 를 내면 `ErrForeignTurn` 으로 그 run 이 막힌다 | R4. 러너가 안 지키면 그 기록이 run 을 끝낸다 (4장, 2026-11-26 고침). 처음 판의 "기한이 끝낸다"는 틀렸다: 계속 다시 붙는 러너는 끊긴 것으로 안 세어진다 |
| 8 | 낡은 계획의 `FailTurns` 가 적용된다 | 한 트랜잭션 |
| 9 | "스키마가 막는다"는 과장 (`OR REPLACE`, `DELETE`) | 삭제 트리거 추가, 문장 고침 |
| 10 | 겹치는 구간에 부모 턴이 잘못 붙는다 | 핵심 규칙으로 없어짐 |

버틴 것 (공격했지만 못 깬 것이다. 막는다는 약속이 아니다): 자리 하나짜리 `Tell`, 낡은 Dispatch 방어, 연결 교체 뒤 낡은 `Tell` (새 연결에 낡은 알림이 가도 R1·R2 가 받아 낸다), 남의 턴에 대한 `turn_end`, abort 와 `turn_end` 가 겹칠 때 `turn_state` 가 두 번 안 남는 것.

## 낡은 Tell (2026-11-28, PR #38 r2)

Quench 가 재현한 것: 한 바퀴가 연결 A 를 보고 Running 턴 T 를 읽은 뒤, T 의 중단이 commit 되고 같은 run 의 새 연결 B 가 붙으면, 그 바퀴의 `Tell(turn T)` 가 B 에 간다. B 가 처음 받는 것이 `stop` 이 아니라 `turn T` 다.

제안은 `Tell` 에 연결 ID 를 넘겨 "그 바퀴가 본 연결"에만 쓰는 것이었다. **안 넣는다. `Runners` 는 그대로다.**

같은 일("중단이 commit 된 턴을 러너가 시작한다")로 가는 문이 셋이고, 연결 ID 는 그중 하나만 닫는다.

| 문 | 연결 ID 없이 | 연결 ID 넣으면 |
|---|---|---|
| `turn T` 가 전선 위에 있을 때 중단 commit | 일어남 | 일어남 (어떤 설계로도 못 막음) |
| RunningTurns 를 읽은 뒤, `Tell` 전에 중단 commit. 연결은 그대로 | 일어남 | 일어남 |
| 위와 같고 그 사이 연결이 바뀜 | 일어남 | 안 일어남 |

`stale.py` 가 두 방식 모두에서 첫째·둘째 문을 찾는다. 세 문 모두 그 뒤가 같다: 러너가 T 를 시작하고, 중단의 commit 이 이미 깨운 다음 바퀴가 `stop T` 를 보낸다. 다음 바퀴는 그 턴이 아직 Running 일 때만 `stop T` 를 보낸다. 거기서 갈린다. `stop T` 가 닿기 전에 어댑터가 끝내면 그 `turn_end` 가 저장되고(보통 `completed`), 그 뒤에 닿은 `stop T` 는 러너가 무시한다 (R2, 이미 끝난 턴). `stop T` 가 먼저 닿으면 러너가 어댑터에 abort 를 넘긴다. 그 뒤의 결과도 먼저 저장된 `turn_end` 가 정한다: 보통 `aborted` 지만 정해진 것은 아니다. 결과 규칙은 4장. 러너의 상태(받은 턴, 스풀)는 연결이 아니라 pod run 에 붙어 있어서 A 든 B 든 러너가 하는 일이 같다.

**고친 것 (2026-11-28, PR #38 r3).** 이 절의 처음 판은 "러너가 멈추고 `turn_end {aborted}` 를 낸다"만 적었다. 틀렸다. Quench 가 실제 코드로 빠른 어댑터가 `completed` 로 끝내는 것을 재현했다. `completed` 는 허용이다: 4장의 "결과는 턴을 끝낸 것이 정한다". 첫째 문(연결 그대로, 전선 위)에서도 똑같이 나오고 어떤 설계로도 못 막는다.

그래서 지킬 것은 "새 연결의 첫 알림은 최신"이 아니라 이 셋이다. 셋 다 지금 성립한다.

- 한 run 에 `stop T` 를 알린 뒤 `turn T` 를 알리는 일은 없다. 루프가 하나고, 자리가 하나고, DB 의 턴 상태와 중단 표시는 앞으로만 간다.
- 낡은 `turn T` 는 러너가 받아 낸다. 이미 받은 턴이면 무시(R1). 중단된 턴이면 다음 바퀴가, 그 턴이 아직 Running 이면, `stop T` 를 보낸다. 턴은 한 번 끝나고 결과는 먼저 저장된 `turn_end` 가 정한다. `stop` 이 닿았다고 `aborted` 가 되는 것은 아니다(4장의 표).
- 끝난 run 에는 쓰지 않는다 (쓰기 직전 토큰 확인, 이건 좁히기만 한다).

회귀 테스트는 "B 가 처음 받는 것이 `stop`"이 아니라 수렴을 본다. 교체가 끼어든 뒤 세 순서를 고정한다. 테스트 어댑터는 규격에 맞는 줄을 낸다 (`context` 먼저, 스텝은 닫고 끝냄). 규격을 깬 출력의 결과는 이 회귀가 볼 것이 아니다:

- `stop` 이 먼저 닿고 어댑터가 abort 에 `aborted` 로 답함: 턴은 Aborted, `turn_end` 하나.
- 어댑터가 먼저 끝냄 (빠른 완료): 턴은 Completed, `turn_end` 하나, 어댑터는 중단 명령을 받지 않음.
- (#39 r1 로 더함, #43 r1 로 좁힘) `stop` 이 먼저 닿았는데 어댑터가 `completed` 로 답함: 어댑터는 abort 를 처리하기 전에 스텝을 이미 끝냈고 `turn_end` 전달만 늦다. 턴은 Completed, `turn_end` 하나.

세 순서 모두에서: run 은 살아 있고(`pod_stopped` 없음), 그 뒤 다음 대기 턴이 그 run 에서 돈다.

못 본 것: 모델은 에이전트 하나고 gateway 안의 hello·교체 순서는 없다. 실제 코드로는 돌리지 않았다.

## 위험

- **기한이 run 을 끝낸다.** 2분 안에 못 멈춘 어댑터, 10분 넘게 끊긴 러너는 파드를 다시 띄워야 한다. 단계 2 에서는 사람이 `pod-run` 을 다시 돌린다. 숫자는 설정값이고 근거 있는 값이 아니다: 실제 러너가 생기면 다시 본다.
- **끝난 run 의 스풀 끝부분은 잃는다.** 토큰이 죽어서 못 온다. 턴은 이미 끝났고 잃는 것은 마지막 기록 몇 개다. gateway 초안의 열린 질문 그대로다.
- **모델·지시문은 알릴 때 값으로 읽는다.** 처음 전송이 유실된 사이에 설정이 바뀌면 새 값으로 돈다. 러너가 실제로 받은 값이 그 턴의 값이다. `PATCH /api/v1/agents/{id}` 가 생겨 이 길에 실제로 닿는다. 규칙은 2026-11-30-agent-update-cli 의 3-1 (도는 턴은 옛 값으로 끝까지, 다시 나가는 `turn T` 는 러너가 R1 로 버림, e2e E17).
- **`StopPods` 를 적용하게 되면** 계획에 사유가 없어서 `pod_stopped` 의 사유를 못 채운다. 단계 3 에서 `domain.Plan` 을 손봐야 한다.

## 뒤에 정할 것

- **`DeleteAgent`**: `domain.OnDelete` 는 지워지는 에이전트의 Running 턴을 Aborted 로 끝내라고 한다. 핵심 규칙과 맞추려면 삭제 트랜잭션이 그 에이전트의 pod run 도 같이 끝내야 한다 ("pod run 종료로 끝남"에 해당). 삭제 PR 에서 그렇게 만든다.
- **시도 번호**: 반대 검토 1번. 로그인 PR 전에.
- **중단 표시가 있는 턴의 `limited`·`auth_required`**: 쥔 로그인이 있으면 `OnTurnEnd` 는 턴을 Queued 로 돌려보내는데, 스키마는 Queued 에 중단 표시를 거절한다. 로그인 PR 에서 정한다 (제안: 중단 표시가 있으면 다시 대기시키지 않고 Aborted 로 끝낸다). L2 에는 쥔 로그인이 없어서 안 일어난다.

## 범위 밖

파드 시작·정지(compute), 로그인·키퍼·`Deliver`, 승인, 일회용 에이전트 정리, `WaitTurn`, `DeleteAgent`, `context_change`, 델타 전달(Stream).

## B 에 미리 알릴 것

- `turn_input` payload 에 `model`·`instructions` 를 넣지 않는다. `Send` 때는 그 값을 모른다. 실제로 돈 값은 어댑터의 `context` 기록에 있다. sketch/records.go 에만 있고 `proto/api` 에는 아직 없으니 규격 변경이 아니다.
- `TurnState`·`Principal` 변환은 처음부터 `internal/towire` 에 둔다.
- `CreateTurn` 의 `turn_state` 는 `setTurnState` 로 쓴다 (이 함수는 B 에서 생긴다).
- `Abort` 를 B 에 넣는다면 Queued 만 끝내고 Running 은 표시만 한다. `abort_at` 열이 그때 필요하다.

## 빌드 순서 (각각 검증 가능한 단위)

store 쪽(1~4)은 루프 없이 증명된다. PR 을 나눌지는 Forge Lead 가 정한다.

1. `internal/towire` + archtest 규칙, 스키마 추가분(`turns_running`, `turns_done_final`, `turns_no_delete`, `abort_at`). 테스트: schema_check.py 의 항목들, 변환 표.
2. `store.Schedule`·`RunningTurns`. 테스트: 같은 상태에서 두 번 돌려도 기록이 한 번, 살아 있는 run 없는 에이전트는 dispatch 안 됨, `decide` 가 본 스냅샷과 적용이 같은 트랜잭션(적용 중 실패시키면 아무것도 안 남음), 지원 안 하는 계획 부분은 오류.
3. `AppendAdapterEvents` 추가분. 테스트: `turn_end` 와 턴 종료가 한 트랜잭션, 남의 턴 id 거절, 끝난 run 거절, 끝난 턴의 `turn_end` 는 기록만, 미래 시각의 `turn_end` 는 `EndedAt` 이 지금으로 잘림.
4. `AbortTurn`, `EndPodRun` 의 턴 종료. 테스트: Queued 중단은 바로 done, Running 중단은 표시와 `turn_abort` 만, 두 번 중단에 기록 한 벌, run 종료 때 표시 있으면 Aborted 없으면 Failed.
5. gateway `Connected`·`Tell`·깨우기. 테스트: 같은 상태 두 번 알리면 한 번 전송, 새 연결은 다시 받음, 느린 러너가 `Tell` 을 안 막음.
6. `control.Tick` + `overdue`. 진짜 store, 가짜 `Runners`, 고정 시계. 테스트: Queued → Running → `turn` 알림, `turn_end` 뒤 다음 턴, "재시작"(같은 DB 에 새 루프·새 gateway) 뒤 같은 `turn` 을 다시 알리고 `turn_state` 는 안 늘어남, 중단 뒤 `stop`, 기한 둘.
7. `factoryd serve` 에 연결 + 진짜 러너와 가짜 어댑터로 끝에서 끝: 보내고 답 받기, 턴 중간에 서버를 죽였다 살려도 턴이 끝나고 기록이 안 빠짐, 중단. 단계 2 확인 항목이 여기서 처음 실제로 돈다.

## docs/design 에 반영할 것 (L 의 PR 에서 같이)

- `module-map.md` 소스 구조: `internal/control/   제어 루프: 일정 한 단계 → 러너에 알림 → 기한`, `internal/towire/   domain → 전송 타입 변환 (순수)`.
- `module-map.md` 의존 방향: "`internal/towire` 는 표준 라이브러리, `internal/domain`, `proto/api` 만 import 한다." "`internal/control` 은 `internal/gateway` 와 `internal/api` 를 import 하지 않는다." "러너에 `turn`·`stop` 을 보내는 것은 `internal/control` 뿐이다." "Running 턴은 러너의 `turn_end` 나 pod run 종료로만 끝난다."
- `sketch/server.go`: `Gateway` 의 `Dispatch`·`Abort` 를 `Connected`·`Tell` 로, `Tick` 이 `internal/control` 에 있다는 것, `Store.ApplyPlan` 을 `Schedule(ctx, now, decide)` 로.
- `sketch/runner.go`: wire 의 `abort` 를 `stop {turn_id}` 로, R1~R4 를 `RunAgent` 주석에.
- `sketch/records.go`: `TurnInputPayload` 에서 `Model`·`Instructions` 삭제.
