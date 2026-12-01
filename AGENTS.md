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
- `cmd/factory` (CLI) 는 `internal/*` 를 import 하지 않는다. 공개 패키지(`proto/api`, `proto/adapter`)와, 답을 읽는 표준 라이브러리 잎 `internal/jsonin` 만 쓴다.
- 하네스 이름으로 분기하지 않는다 (`if harness == "pi"` 금지).

다섯 줄 모두 `internal/archtest` 테스트가 검사한다.

## 확인

PR 마다 아래 넷이 통과해야 하고, 그 출력을 PR 본문에 붙인다 (CI 도 같은 것을 돈다).

```
go vet ./...
scripts/check-fmt.sh
scripts/check-no-env.sh
go test -count=1 ./...
```

사용자에게 보이는 동작(API, 스트림, 중단, 페어링, 재시작, 어댑터 규격)을 바꿨으면 [`.claude/skills/verify-factory/`](.claude/skills/verify-factory/SKILL.md) 로 진짜 프로세스를 띄워 증명한다. 어느 변경을 어느 e2e 시나리오와 여정으로 보는지는 그 `features/README.md` 의 표에 있다.

## 되풀이된 실수와 그것을 막는 것

| 규칙 | 막는 것 |
|---|---|
| 어댑터 줄을 읽는 코드는 스키마(`proto/adapter/schema/`)가 허용하는 모양을 다 받는다. 스키마가 모양을 안 정한 값(`context.tools` 의 항목 등)은 `json.RawMessage` 로 받는다 (리뷰 #42 r1, #59 r1) | `TestAdapterLineTakesWhatTheSchemaAllows` (`go test ./internal/domain`) |
| 모양이 자유로운 JSON(스키마가 키를 안 정한 객체)은 구조체로 풀지 않고 `map[string]json.RawMessage` 의 정확한 키로 읽는다: Go 구조체 디코더는 키의 대소문자를 안 가린다 (리뷰 #27 r1, #59 r2) | `TestToolNamesReadTheExactKey` (`go test ./internal/domain`). 바깥 입력은 `internal/jsonin` |
| 명령은 출력 쓰기 오류를 버리지 않는다: 결과를 못 내보냈으면 0 으로 끝나지 않는다 (리뷰 #37 r1, #61 r1) | `TestEveryCommandFailsWhenStdoutFails` (`go test ./cmd/factory`): 명령 표의 모든 명령을 실패하는 표준 출력으로 돌린다. 새 명령은 거기 한 줄이 없으면 실패 |
| 쓰는 호출(POST·PATCH)의 성공 답은 요청과 맞을 때만 받는다: 해지된 기기의 페어링, 다른 이름·부모의 에이전트, 준 값이 아닌 모델. 맞지 않으면 4 이고 그 답으로 아무것도 안 쓴다. id 로 읽은 답도 그 id 여야 한다 (리뷰 #61 r3, #63 r1) | `TestEveryWriteChecksItsAnswer` (`go test ./cmd/factory`): 명령 표의 모든 명령에 맞지 않는 답과 4, 또는 비교할 답이 없는 이유가 한 줄씩 있다. 새 명령은 그 줄이 없으면 실패 |
| CLI 는 서버의 답을 한 길로만 읽는다: `readAnswer` = UTF-8 → 디코드 → 타입을 따라 걷기 (CLI 가 읽는 부분에 중복 키·짝 없는 서로게이트(`jsonin.Surrogates`)·대소문자만 다른 키가 없고, 필수 필드가 정확한 이름으로 null 아니게). `json.RawMessage` (기록의 payload, 어댑터 원문)는 저장된 그대로 넘긴다: 거절하면 저장된 기록을 못 읽는다 (리뷰 #65 r1). `encoding/json` 은 바이트에 적힌 것과 다른 값을 조용히 읽어서, 경우마다 따로 막으면 라운드마다 구멍이 나왔다 (리뷰 #61 r2, #63 r2~r4, Shared agent-update-cli rationale 4-7) | `client.call` 이 성공 답과 오류 답을 모두 `readAnswer` 로 읽는다. `TestReadAnswer`, `TestEveryWriteRefusesAnAnswerThatIsNotText`, `TestARawPayloadPassesAsStored`, `TestPairingLockedNeedsItsWait`, 에이전트 답은 `TestAnswersNeedEveryField`. 서로게이트 규칙은 `jsonin` 의 `TestObject` 가 원본 |
| 사용자가 친 id 나 이름은 그것이 가리키는 에이전트에만 닿는다. `api.AgentIDPrefix`(`ag_`) 뒤에 한 글자 이상이면(`isID`) id 일 뿐이다: `GET /agents/{id}` 만 묻고, 404 (낡은 답이어도)나 지운 에이전트에서 이름으로 넘어가지 않는다 (404 면 id 로 읽었다고 말한다). 그 밖은 이름일 뿐이다: `GET /agents?name=`. id 처럼 생긴 이름의 에이전트는 id 로 부른다. 서버 답의 id·부모 id 도 그 모양이어야 받는다: 아니면 사용자가 그 id 를 다시 칠 때 이름으로 읽힌다 (리뷰 #63 r2·split r1~r4, #64 r3, Shared agent-update-cli cli.md 1절) | `resolveAgent`·`validAgent`·`isID` (`cmd/factory/resolve.go`). `TestAnIDReachesOnlyItsAgent`, `TestCreateChecksWhatTheServerFillsIn`, `TestAgentCreateListSet` 의 지운 id 경우 |
| 쪽으로 오는 목록(`GET /agents`)은 쪽마다 요청과 맞아야 받는다: 답의 `after`·`name` 이 보낸 것, 빈 쪽도 (다른 커서나 다른 이름의 쪽을 받으면 같은 이름의 둘째가 숨는다), `next` 가 마지막 id (빈 쪽이면 보낸 `after`), 에이전트 없는 쪽 뒤에는 끝, (만든 시각, id) 가 쪽을 넘어서도 늘기만 함, 읽는 내내 같은 id 두 번 없음, `?name=` 이면 그 이름만. 아니면 4 이고 쓰지 않는다. 같은 쪽을 되풀이하는 서버에서 끝없이 돌지 않는다 서버는 답에 돌려줄 `name` 을 생성과 같은 이름 규칙 한 곳(`checkAgentName`: UTF-8, 1~64자, 제어 문자 없음)으로 먼저 검사한다: 잘못된 바이트는 U+FFFD 로 돌아와 다른 이름이 된다 (Shared agent-update-cli 4-5, #63 r2, #71 r1~r3) | `agentPages`·`inOrder`·`unseen` (`cmd/factory/resolve.go`), `TestAgentPagesMustMatch`. 서버 쪽은 `store.Agents` 의 `TestAgentsPagesEveryLiveAgentOnce`·`TestAgentPagesUseAnIndex`, `TestAgentListPagesOverHTTP` (이름 검사 포함), `TestNamePatternIsTheServers` |
| CLI 의 SIGINT·SIGTERM 은 명령이 어디서 기다리든 130 으로 끝낸다. context 를 안 받는 곳(FIFO 인 설정 파일·`@file`, 아무도 안 읽는 파이프, 터미널)에서 기다려도 끝나고, 종료 코드는 오류를 찍은 **뒤에**, 신호 등록을 풀어 오는 중인 신호까지 받은 뒤에 정한다: 오류를 쓰는 동안 온 신호도, 명령이 스스로 끝난 순간 아직 안 닿은 신호도 130 이다. 읽는 쪽이 닫힌 파이프는 SIGPIPE(141) 가 아니라 쓰기 오류로 돌아오고, 유예 중 두 번째 신호도 프로세스를 죽이지 않는다. 명령마다 취소 가능한 읽기·쓰기를 따로 만들면 빠지는 곳이 나왔다 (리뷰 #35 r2, #61 r1~r3, #62 r1, #73 r1·r2) | `run` 이 명령을 고루틴(`runOne`)에서 돌리고 신호 뒤 등록을 둔 채 `signalGrace` 만 기다린 다음 130, 스스로 끝나면 `stop`(`signal.Stop`) 뒤 신호를 한 번 더 본다. `runOne` 은 찍은 뒤 `ctx.Err()` 를 본다. `interrupts` 가 SIGPIPE 도 받는다. `TestTheCodeIsDecidedAfterPrinting`, `TestASignalOnItsWay`, 진짜 바이너리로 `TestASecondSignalInTheGrace`, `TestCtrlCWithOutputBlocked` (`GOMAXPROCS=1`, 신호 직후 읽기·200 ms 뒤 읽기·닫기, stdout·stderr, SIGINT·SIGTERM), `TestCtrlCWhileAFileIsRead`, `TestCtrlCWhileConnectWaits` (`go test ./cmd/factory`) |
| 답 한도는 API 계약의 상수다: 기록은 `api.MaxRecordBytes` + 1 MiB, `Turn` 은 `api.MaxTurnBytes` (끝난 상태가 어댑터 한 줄의 final_text·error 를 담아 32 MiB 가 된다). CLI 가 크기를 스스로 셈하지 않고, 서버 테스트가 상수를 지킨다 (리뷰 #64 r1, #73 r1) | `abort` 는 `callUpTo(ctx, api.MaxTurnBytes, …)`. 게이트웨이의 `TestTheLargestTurnFitsMaxTurnBytes` (진짜 게이트웨이·store·API, U+2028 로 찬 `turn_end`, CLI 프로세스 두 모드), `internal/api` 의 `TestTheLargestInputFitsMaxTurnBytes` |
| CLI 가 "다시 하라"고 찍는 명령은 처음과 같은 연결(CLI 가 읽은 주소 글자와 토큰)에서만 보낸다. 같은 주소·토큰으로 다른 서버에 닿는 것(프록시 변수·DNS·DB 복사본)은 클라이언트가 닫을 수 없어 약속 밖이다: 프록시 변수를 무시하게 만들지 않는다 (rationale 4-10). 그 연결은: 해석한 에이전트 id (이름은 그 사이 다른 에이전트 것이 될 수 있다), 같은 서버·자격 증명 (`--server`·`--token-hash`: 기기 id 가 아니라 토큰을 본다, `FACTORY_TOKEN` 의 기기 토큰은 연결에 기기가 없다. 다르면 3 이고 아무것도 안 보낸다), 원래 플래그의 값 (지정 여부가 아니라) 은 `--` 앞, id 와 메시지는 `--` 뒤에 한 인자씩 (`-` 로 시작하는 메시지; 표준 입력이면 그렇게 말함). 시도 중 하나라도 저장됐을 수 있으면 마지막 시도가 서버에 닿지 않았어도 키를 찍는다. 고정은 실제로 부르는 주소로 한다: 표시용으로 고친 주소로 대조하면 다른 서버에 닿는다. 그래서 서버 주소는 읽는 모든 길 (connect, 저장 파일, `FACTORY_SERVER_URL`) 에서 `checkServerURL` 을 지나야 하고 (사용자 정보·쿼리·조각이면 거절, 주소는 안 찍음), 찍는 주소가 부르는 주소다. 사용자가 준 `--server`·`--token-hash` 값은 오류에 다시 안 찍는다 (토큰일 수 있다) (리뷰 #64 r4, #74 r2·r3, #75 r1~r3) | `again`·`tokenHash`·`isTokenHash` (`cmd/factory/turn.go`), `loadConn` (`cmd/factory/conn.go`), `TestConnectionFromTheEnvironment` (환경 변수·파일의 비밀번호·쿼리·조각 주소: 1, 호출 0, 안 찍힘). 진짜 서버로 `TestAskAgainReachesTheTurn` (답 셋 다 잃음, 찍힌 명령을 `sh` 로 나눠 `FACTORY_TOKEN` 으로 다시 실행, 같은 이름의 둘째 에이전트, 다른 서버·다른 기기 토큰(저장·환경 변수)은 3 이고 POST 0), `TestAskSendsAgainWithTheSameKey` (첫 시도 저장 뒤 연결 거절, `--new=false` 등, 다른 연결의 3 에 준 비밀번호 없음, 해시 모양 아닌 `--token-hash` 2), `TestAskInterruptedWhileSending` (표준 입력) |
| 서버 주소의 규칙은 `checkServerURL` 하나이고, 그것이 내는 주소는 다시 넣어도 같다: connect 가 저장한 주소는 파일과 `FACTORY_SERVER_URL` 에서 그대로 다시 읽힌다. 디코딩된 `url.URL` 의 필드를 이어 붙여 다시 쓰지 않는다 (`u.String()`): IPv6 zone 의 `%25` 가 빠져 저장한 주소를 다시 못 읽었다 (리뷰 #75 r4) | `TestCheckServerURL` 의 `readsBack` (통과하는 모든 주소를 저장·환경 변수로 다시 읽음, zone 주소 둘), `TestConnectionFromTheEnvironment` |
| 한 턴을 여러 답으로 읽으면 (POST 답, 스트림, 끝난 뒤 GET) 모두 같은 턴이어야 받는다: 스트림의 기록은 모두 그 턴의 에이전트 것 (`ask` 는 POST 답의, `log` 는 첫 기록의), 끝난 뒤 GET 은 POST 답과 id·세션·에이전트·보낸 이·입력·만든 시각이 같고 상태가 스트림의 done 과 같다. `turn_state` 는 서버가 쓴 것만 (아니면 찍기·커서 전에 4: 넘기고 상태로 안 읽으면 커서가 진짜 done 을 지나친다), done 뒤의 `turn_state` 도 4. 기록의 payload 는 JSON 객체. 아니면 4 이고 그 답을 안 찍는다. 스트림의 줄·이벤트가 한도를 넘는 것도 내용 오류라 다시 붙지 않는다 (리뷰 #64 r2, #75 r1) | `stream` 의 에이전트 검사, `sameTurn`·`sameState` (`cmd/factory/turn.go`), `validRecord`. `TestAskRefusesABadStream` (다른 에이전트, payload `[]`, 긴 줄·이벤트, 둘째 done, `--json` GET 의 여덟 경우), `TestLog` (두 모드, `derived` turn_state) |
| 사용자가 준 경로는 OS 가 읽는 그대로 쓴다. `filepath.Dir`·`Clean` 으로 `..` 를 먼저 지우지 않는다: 심볼릭 링크 아래에서 다른 곳이 된다 (리뷰 #41 r2, #61 r1) | `cmd/factory` 는 `TestNoPathCleaning` 이 `filepath.Join·Dir·Clean·Abs·Rel` 을 막고 `joinRaw`·`parentOf` 를 가리킴, `TestSaveConnUnderASymlink`·`TestDefaultConfigPathUnderASymlink`. 그 밖의 곳은 판단: 리뷰 |
| 공개 주석(`proto/api`, `openapi.yaml`)은 코드가 보장하는 것만 말한다. 기록이 "없다"는 것에서 결론을 내리게 쓰지 않는다 (리뷰 #45 r1, #59 r1) | 판단: 리뷰 |
| 다른 읽기로 얻은 집합(에이전트 목록 등)으로 기록을 거를 때, 그 집합을 읽은 순간의 최신 기록 id 를 넘어 읽지 않는다. 넘으면 커서가 걸러진 기록을 지나쳐 영영 못 본다 | `store.AgentSet`: 집합과 id 를 한 트랜잭션에서 읽고, 필드가 숨어 있어 store 밖에서는 id 없는 집합을 못 만든다. `EventsAfter` 가 그 id 를 상한으로 쓴다. `TestAgentSet`, `TestAgentSetIsARead`, `TestRecordsChildMadeWhileReading` |
| 서버가 쓰는 JSON(저장하는 payload, 답, SSE)은 HTML 용 이스케이프를 하지 않는다: `json.Marshal` 은 `<` 를 여섯 바이트로 써서 기록 하나가 여섯 배가 됐다. 그 대신 JSON 답에는 `X-Content-Type-Options: nosniff` (리뷰 #64 r1·r2, Shared agent-update-cli rationale 4-6) | `towire.JSON`. `TestServerWritesJSONThroughJSON` (`go test ./internal/towire`) 이 `internal/api·store·gateway·control` 의 `json.Marshal`·이스케이프를 안 끈 `json.NewEncoder` 를 막고 `towire.JSON` 을 가리킴. nosniff 는 `internal/api` 테스트의 `read` 가 모든 JSON 답에서 봄 |
| 기록 하나의 최대 크기는 서버의 약속 `api.MaxRecordBytes` 이고, 기록을 만드는 쪽이 그것을 지킨다: `context_change` 같은 요약은 복사하는 크기를 스스로 제한한다 (이름은 목록마다 16 KiB 까지, 나머지는 셈; 긴 모델 이름은 뺌). 어댑터 규격을 좁히지 않는다. 한도 전에 저장된 기록도 지킨다: 기록은 append-only 라 고쳐 쓰지 않고, 내보낼 때(`towire.Record`) 같은 `domain.Bound` 로 묶고, 서버가 쓴 다른 기록은 옛 HTML 이스케이프를 푼다 (rationale 4-6, 리뷰 #66 r1·r2) | `TestAContextChangeStoredBeforeTheBound` (옛 factoryd 가 쓴 37 MB 기록과 그 다음 기록), `TestATurnStateStoredEscaped` (44 MB turn_state, GET 과 Follow), `TestUnescapeHTML`, 게이트웨이의 `TestTheLargestRecordFitsMaxRecordBytes` (진짜 gateway·store·`GET /records`, U+2028 줄이 2배), `TestTheLargestContextChange` (300 KiB 이하), `domain` 의 `TestDiffContextLeavesOutWhatIsTooLong` |
| 기록을 읽는 클라이언트는 기록 하나의 크기를 서버 속사정에서 계산하지 않는다: 답마다 `api.MaxRecordBytes` + 1 MiB 를 받는다 (리뷰 #42 r1, #64 r1·r2) | CLI 의 `TestAuditReadsTheLargestRecord` (진짜 서버가 보내는 가장 큰 기록, U+2028 어댑터 줄, 과 그 다음 기록을 두 출력 모드로) |
| CLI 의 `--json` 도 서버처럼 HTML 이스케이프를 하지 않는다: 저장된 payload 의 `<`·`&` 가 `\u003c`·`\u0026` 이 되어 API 와 바이트가 달랐다 (리뷰 #66 r3, #64 r4) | `printJSON` (`cmd/factory/args.go`), `TestAuditPassesAPayloadAsStored`, `TestLog` (`<old>&`) |
| 테스트는 `openapi.yaml` 을 YAML 파서로 `internal/openapidoc` 한 곳에서 읽고, 검사가 허용 목록(`openapidoc.Only`)에 넣은 낱말은 그 검사가 값까지 적용한다: 넣고 값을 안 보면 그 규칙이 바뀌어도 통과한다 (`type` 이 그랬다). 지금 적용하는 범위: `Error` 는 최상위 `type: object` 와 필드마다의 `type`·`minimum`·`minLength`, 코드별 `required`; `TurnState` 는 최상위 `type: object`, `required: [type]`, 상태별로 있어야 하고 없어야 하는 키 (필드 타입은 아직 안 본다). 문서 모양은 문서 하나, 문자열 키, 값 있는 키, 앵커·별칭 없음 (별칭은 노드에 안 보이는 null 이 된다). 숫자 값(`.inf` 등)이 JSON 으로 쓸 수 있는지는 아직 안 본다 (리뷰 #68 r1, #72 r1·r2·r3, rationale 4-9) | `openapidoc` 의 `TestParse`·`TestTheDocumentIsWhole`, `TestErrorSchemaSaysWhatComesWithACode` (`go test ./proto/api`: 최상위·필드 `type`), `TestOpenAPITurnStateIsWhatIsWritten`. archtest 가 YAML 파서를 테스트 밖에서 막음 |
| `fv` 와 여정 검사는 `factory` 바이너리를 백그라운드로 돌리지 않는다: fv 에서는 `fv cli` 와 `fv adapter-test` 안에서만, 앞에서 끝날 때까지 기다린다. 그것을 fv 의 백그라운드 작업(`cli-start`·`cli-wait`·`cli-signal`)으로 하자 이름 재사용, 대기자 둘, 시작 기록과 기한 사이의 틈에서 같은 계열의 경쟁이 9라운드 나왔다 (리뷰 #47 r3, #76 r1–r3, #77 r1, #78 r1–r4, #79 r1–r3): 고치지 않고 뺐다 | `selftest guards` 의 `guard-cli-only-in-the-foreground` (fv 에서 바이너리를 돌리는 함수가 `cmd_adapter_test`·`cmd_cli` 뿐: #79 의 fv 는 `cmd_cli_start` 가 더 있어 실패). ask 가 따라가는 중의 SIGINT·SIGTERM 130 은 `TestCtrlCWhileAskFollows` (진짜 바이너리) |
| 테스트의 "아무도 안 듣는 주소"는 그 포트를 테스트 내내 잡아 둔다 (바인드만 하고 listen 안 한 소켓): 닫기만 하면 다른 테스트 서버(같은 테스트의 httptest, 다른 패키지)가 그 포트를 받아 "서버 없음" 이 200 이 됐다 (CI #82 769f7ce) | `cmd/factory/closed_unix_test.go` 의 `closedAddr`, `TestClosedAddrStaysRefused` (닫기만 하는 옛 helper 로는 실패). 그 소켓은 close-on-exec (`syscall.ForkLock` 아래): 테스트가 띄운 자식이 물려받으면 테스트가 끝나도 포트가 안 풀린다 (리뷰 #85 r1). `TestClosedAddrIsNotInherited` (포트를 잡은 채, 부모가 넘긴 그 디스크립터 번호와 주소를 자식인 테스트 바이너리가 직접 봄: 범위를 훑으면 범위 밖 번호를 놓치고 다른 주소의 소켓을 잡았다, 리뷰 #91 r1; close-on-exec 없으면 실패, 1023 넘는 번호에서도) |
| 여정 검사의 합계 줄 대조(`same_total`)는 기록 줄 바로 다음 줄이 `steps N` (정수)으로 시작하고 `total` 필드가 하나, 끝이 `total S.mmms` 일 때만 읽는다 (리뷰 #82 r1–r3, #85 r1) | `selftest guards` 의 `guard-lines-total-*` (`-steps-not-a-number`·`-steps-missing` 은 04b9370 의 `same_total` 로는 통과돼 실패) |
| Go 테스트는 시간이 아니라 일어난 일(채널, 카운터, 관찰된 상태)을 기다린다. 시간은 실패의 상한으로만 쓴다(`eventually`). "200ms 면 핑 열 번", "답하는 러너의 pong 은 20ms 안" 같은 가정은 CI 가 바쁠 때 깨졌다(#91 CI run 46614695741: `TestUnansweredPingDropsTheConnection`) | `internal/gateway` 의 `TestUnansweredPingDropsTheConnection` (러너가 받은 핑을 `OnPingReceived` 로 셈, 끊김을 wake 로 봄; 옛 테스트는 늦은 pong 주입에서 실패) |
