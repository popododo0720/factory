# 모듈 지도

상태: **6판 (2026-11-25).** 5판은 클라이언트 연결을 더했다 (rationale 4-7). 6판은 빌드 중 마찰로 전송 타입을 `proto/api` 로 옮겼다 (rationale 4-8). 이름(`factory`, `factoryd`)은 임시.

## 실행 단위

| 실행 단위 | 어디서 도나 | 하는 일 |
|---|---|---|
| `factoryd` | 클러스터 안, 파드 1개 | 중앙 서버. API, 저장소, 스케줄, 파드 생성·삭제, 러너 연결 |
| `factory` | 사람 PC, 그리고 모든 에이전트 파드 안 | CLI. 같은 API를 기기 토큰 또는 에이전트 토큰으로 호출 |
| 클라이언트 앱 | 데스크톱, 폰 (코어 레포 밖, 별도 담당) | `proto/api` 문서만 보고 만든다. 서버 주소와 일회용 코드로 연결. CLI와 같은 API |
| `factory-runner` | 서버가 띄우는 모든 파드의 PID 1 | 에이전트 파드: 어댑터와 서버 사이 중계, 이벤트에 시각을 찍어 보관·재전송, 받은 토큰을 파일로 씀. 키퍼 파드: 키퍼 출력을 서버로 전달 |
| 어댑터 | 에이전트 파드 안, 러너의 자식 | 하네스 CLI를 몰고 이벤트를 규격대로 번역. 플러그인이 제공 |
| 키퍼 | 로그인마다 1개인 키퍼 파드 안 | 로그인을 갱신하고 단기 토큰을 출력. 로그인이 있는 플러그인만 제공 |

## 데이터 흐름

```mermaid
flowchart LR
  H[사람의 기기: CLI / 데스크톱 앱 / 폰] -->|api 포트: HTTPS + SSE, 기기 토큰| S[factoryd]
  S <-->|SQLite| DB[(agents, turns, events, logins)]
  S -->|Pod, PVC, 네트워크 정책| K[Kubernetes + Kata]
  subgraph POD[에이전트 파드 = Kata microVM]
    R[factory-runner] <-->|stdio JSONL: 어댑터 규격| A[어댑터]
    A --> C[하네스 CLI: pi 등]
    C -->|셸 도구| CLI[factory CLI]
  end
  R -->|runner 포트: WebSocket, 파드가 서버로 접속| S
  CLI -->|HTTP, 에이전트 토큰| S
  subgraph KP[키퍼 파드: 로그인마다 1개]
    KR[factory-runner] <-->|stdout: 키퍼 규격| KK[키퍼]
    KK --- LV[(로그인 볼륨)]
  end
  KR -->|단기 토큰| S
  S -->|단기 토큰을 파일로| R
```

## 소스 구조

```
cmd/factoryd/            서버 main
cmd/factory/             CLI
cmd/factory-runner/      러너 main
proto/adapter/           [공개] 어댑터·키퍼 규격(SPEC.md, JSON Schema, Go 타입) + 적합성 검사   ← sketch/adapter_protocol.go
internal/domain/         타입과 순수 규칙. I/O 없음                  ← sketch/domain.go
internal/store/          SQLite. 유일한 원본
proto/api/               [공개] HTTP API의 전송 타입(Go, 표준 라이브러리만) + 문서(OpenAPI). 클라이언트 앱과 CLI가 보는 유일한 것   ← sketch/records.go
internal/towire/         domain → 전송 타입 변환 (순수)
internal/control/        제어 루프: 일정 한 단계 → 러너에 알림 → 기한
internal/api/            HTTP 핸들러, 토큰 → Principal (`Authenticate` 한 곳), SSE, 전송 타입 ↔ domain 변환(들어오는 요청은 여기서 검사)
internal/runnerwire/     러너↔서버 메시지 타입 (비공개, 표준 라이브러리만)
internal/gateway/        러너 WebSocket, 파드에서 온 메시지 검사, 이벤트 수신·중복 제거
internal/compute/        BuildPod(순수), 정책 생성(순수), Kubernetes 적용
internal/runner/         러너 본체                                   ← sketch/runner.go
harness/pi/              pi 데스크톱 이미지(Ubuntu LTS, Xvnc, XFCE, 브라우저) + pi 어댑터 + pi 키퍼 (Node)
charts/factory/          헬름 차트. 서버 설치, 한도, 하네스 등록 (Flux 가 HelmRelease 로 적용)
```

서버 쪽 시그니처는 `sketch/server.go`. 기록(Event)의 종류별 Payload 와 Principal 등 닫힌 타입의 JSON 모양은 `sketch/records.go` (`proto/api` 에 둔다).

## 의존 방향 (어기면 안 되는 것)

- `internal/domain` 은 아무것도 import 하지 않는다 (표준 라이브러리만).
- `proto/adapter` 는 아무것도 import 하지 않는다. 플러그인 작성자가 보는 유일한 패키지.
- `harness/pi` 는 어댑터 규격 문서(`proto/adapter/SPEC.md`, JSON Schema)만 본다. Go 패키지를 import 하지 않는다(Node로 짠다). `internal/*` 를 보면 "규격만으로 만들 수 있다"가 깨진다.
- `cmd/factory`(CLI)는 `proto/api` 에 있는 것만 쓴다. `internal/*` 를 import 하면 문서와 실제 API가 어긋나도 모른다. 클라이언트 앱이 같은 문서로 만들어지므로 CLI가 그 문서의 첫 사용자다. `internal/archtest` 가 검사한다 (이 모듈에서는 `proto/api`, `proto/adapter`, 그리고 서버의 답을 읽는 표준 라이브러리 잎 `internal/jsonin` 만: Shared agent-update-cli rationale 4-7).
- `proto/api` 는 아무것도 import 하지 않는다 (표준 라이브러리만). 닫힌 타입은 `"type"` 꼬리표가 붙은 납작한 구조체 하나로 적는다. `internal/domain` 에는 API용 JSON 태그와 `MarshalJSON` 이 없다. 둘 사이 변환은 `internal/api` 한 곳에만 있다. 이유: Go는 인터페이스 필드로 디코딩을 못 해서, domain 타입을 그대로 내보내면 그걸 담는 구조체마다 `UnmarshalJSON` 이 붙는다 (빌드 2단계에서 4번 반복됨).
- `internal/towire` 는 표준 라이브러리, `internal/domain`, `proto/api` 만 import 한다.
- `internal/control` 은 `internal/gateway` 와 `internal/api` 를 import 하지 않는다. 러너에 `turn`·`stop` 을 보내는 것은 `internal/control` 뿐이다.
- Running 턴은 러너의 `turn_end` 나 pod run 종료로만 끝난다.
- `internal/runnerwire` 는 아무것도 import 하지 않는다 (표준 라이브러리만). `internal/runner` 는 `internal/store`·`internal/gateway`·`internal/api` 를 import 하지 않는다.
- WebSocket 라이브러리(`github.com/coder/websocket`)는 `internal/gateway` 만 import 한다. 러너가 접속하는 코드를 만들 때 `internal/runner` 까지 넓힌다.
- `internal/compute` 만 Kubernetes 클라이언트를 import 한다.
- 서버 코드 어디에도 하네스 이름으로 분기하는 코드가 없다 (`if harness == "pi"` 금지).

## 상태의 주인

| 상태 | 주인 | 나머지는 |
|---|---|---|
| 에이전트, 세션, 턴, 로그인 상태, 승인 대기 건 | SQLite (`store`) | 파드·PVC는 여기서 파생 |
| 연결된 기기, 기기 토큰·연결 코드의 해시 | SQLite (`store`) | 토큰 원문은 그 기기만 가짐. 서버에 기기별 화면 상태 없음 |
| 파드 실행(run), 파드 토큰의 해시 | SQLite (`store`) | 토큰 원문은 그 파드만 가짐. 에이전트당 살아 있는 run 하나 |
| 모델·지시문 | SQLite의 에이전트 설정 | 파드는 안 갖고 있음. 턴마다 받음 |
| 스크린샷 등 큰 내용 | 서버 볼륨의 파일 저장소 (해시 주소) | 이벤트에는 참조만 |
| 대화의 마지막 `context` 기록 | `sessions.context_event` (사본, `events` 가 말하는 것) | 쓰는 곳은 `store` 의 `contextChange` 하나. `context_change` 를 쓸 때 앞 스냅샷을 기본 키로 찾으려고 둠 |
| 실행 기록과 감사기록 | `events` 테이블 (추가만, 서버 기록 + 어댑터 기록) | Step·ToolCall·타임라인·변경 내역은 `domain` 의 순수 함수로 계산 |
| 스트림 (Stream·Follow) | 저장 안 함 | 기록은 메모리에 쌓지 않는다. 스트림은 DB 를 id 로 읽고, store 의 commit 뒤 알림은 힌트다 |
| 에이전트 상태 (asleep/working…) | 저장 안 함 | 스냅샷에서 계산 |
| 대화 맥락 (하네스 세션 파일) | 어댑터, `FACTORY_SESSION_DIR` | 서버는 내용을 모름 |
| 구독 로그인 파일 | 키퍼 파드 하나, 로그인 볼륨 | 에이전트 파드는 볼륨을 못 봄 |
| 단기 토큰 | 서버 메모리 (키퍼가 내놓은 것) | 저장·기록 안 함. 에이전트 파드에는 파일로 전달 |
| 토큰·키 값 | Infisical → Kubernetes Secret | 서버는 이름만 앎 |
| 하네스 등록, 한도, Kata 지정 | 헬름 차트 값 (`values.yaml`) | 서버는 읽기만 함. API로 못 바꿈 |
