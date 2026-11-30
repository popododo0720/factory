# factory CLI

사람이 자기 PC 에서 `factory` 바이너리로 서버에 붙고 기기와 에이전트를 다루고 턴을 멈춘다. 설계는 Shared `2026-11-30-agent-update-cli/cli.md`. 표준 출력은 결과만, 오류는 표준 오류에 `factory: <code>[/<reason>]: <글>` 한 줄, 종료 코드는 0·1·2·3·4·130 여섯 개다. 연결은 `FACTORY_SERVER_URL`·`FACTORY_TOKEN` 둘 다 있으면 그것, 없으면 `FACTORY_CONFIG`(또는 사용자 설정 폴더의 `factory/config.json`) 파일이다.

## Sub-features

- `cli-connect`: `factory connect <url>` 이 코드(표준 입력 한 줄 또는 `--code`)를 토큰으로 바꿔 파일에 저장. 파일 `0600`, 만든 폴더 `0700`. 출력 `connected to <url> as dv_… (<name>)`, `--json` 이면 `Device`. 토큰은 어디에도 안 찍힌다.
- `cli-devices`: `device pair` 는 `code:`·`expires:` 줄 (`--json` 은 `Pairing`), `device ls` 는 표와 `this device`·`revoked <시각>` (`--json` 은 `DeviceList`), `device revoke <id>` 는 `revoked <id>`.
- `cli-agents`: `agent create <name> --harness H --model M [--parent A] [--pod always|on-demand] [--instructions T|@file] [--secret S]… [--login-group G] [--spawn-disposable P --spawn-standing P]` 는 `<id> <name>` 과 `harness …, model …, pod …` 줄 (`--json` 은 `Agent`). 자식이 둘 다 생략하면 부모 것을 쓴다. `agent ls` 는 표 ID, NAME (깊이마다 두 칸 들여씀), HARNESS, MODEL, POD (`--json` 은 에이전트마다 `Agent` 한 줄, 쪽이 오는 대로). `agent set <agent> [--model M] [--instructions T|@file]` 는 `<id> <name>`, 준 항목의 저장된 값(`model M`, `instructions N chars`), `applies from the next turn`. 무엇이 바뀌었는지는 안 말한다 (API 가 안 알려 주고, 읽은 뒤 다른 변경이 끼어들 수 있다: `agent_changed` 기록이 원본). 플래그가 둘 다 없으면 2, UTF-8 이 아닌 값·파일도 2 (오류는 값이 아니라 플래그 이름을 찍는다). `<agent>` 와 `--parent` 는 글자가 정한다: `ag_` 뒤에 한 글자 이상이면 id 로만 찾고 (`GET /agents/{ref}`, 지운 에이전트도), 404 면 1 `not_found` 와 "id 로 읽었다, 그런 이름의 에이전트는 id 로 부른다" 한 줄. 이름으로 넘어가지 않는다. 그 밖은 이름으로만 찾는다 (`GET /agents?name=`, 그 이름의 살아 있는 에이전트 하나). 목록은 쪽으로 온다 (`after`·`limit`·`name`, 쪽마다 1 MiB 이하, `end` 까지 읽음. `name` 이 에이전트가 가질 수 없는 이름(UTF-8 아님, 65자 이상, 제어 문자)이면 400): 크기 한도가 없다 (E3b). 쪽은 요청과 맞아야 받는다: 답의 `after`·`name` 이 보낸 것 (빈 쪽도), `next` 가 마지막 id (빈 쪽이면 보낸 `after`), 에이전트 없는 쪽 뒤에는 더 없고, (만든 시각, id) 순서가 쪽을 넘어서도 늘기만 하고, 읽는 내내 같은 id 두 번 없고, `?name=` 쪽은 그 이름만. 아니면 4. 서버와 CLI 는 같이 바꾼다: E3b 전 CLI 는 첫 쪽만 읽는다. 서버 답의 id·부모 id 도 `ag_` + 한 글자 이상이어야 받는다. 지운 에이전트에 쓰면 서버의 거절: `set` 은 1 `refused/agent_deleted`, `create --parent` 는 1 `refused/parent_gone`. `--harness`·`--model`·`--parent` 를 빈 값으로 주면 2 (생략과 다름). 사람용 출력에서 제어 문자가 든 모델·하네스는 따옴표로 한 줄 (`--json` 은 저장값 그대로). 이름 `.`·`..` 은 id 가 될 수 없어서 이름으로만 찾는다 (경로에 넣으면 프록시가 정리한다). 답에 API 가 늘 보내는 필드가 없거나 null 이면 4. 쓰는 답이 요청과 안 맞으면(다른 이름·부모·id, 준 값이 아닌 모델·지시문) 4. 같은 이름이 여럿이면 1 과 id 목록, 없으면 1 `not_found`, 지운 에이전트에 `set` 은 1 `refused/agent_deleted`. 4 뒤에 다시 하면: `agent create` 는 둘을 만들지 않지만 거절 사유는 `name_taken` 만이 아니다 (`children_limit` 등). 첫 것이 됐는지는 `agent ls` 에서 부모와 이름으로 본다 (4 로 끝날 때 표준 오류가 말함). `agent set` 은 같은 결과.
- `cli-abort`: `abort <turn id>` 는 `POST /turns/{id}/abort` 의 답(지금의 턴)을 한 줄로: `<id> aborted` (대기 중이던 턴은 바로 끝남, 이미 중단으로 끝난 턴도), `<id> asked to stop, still running` (도는 턴은 표시만 되고 러너가 멈출 때 끝남), `<id> already done (<outcome>)` (`completed`·`failed`). `--json` 은 `Turn`. 다시 해도 같은 결과. 답이 다른 턴이거나, `queued` 거나, 상태가 제 필드를 다 갖지 않았거나 남의 필드를 가졌으면 4. 없는 턴은 1 `not_found`, 빈 id 는 2. id 는 경로의 한 마디로 이스케이프해서 보낸다.
- `cli-signals`: 명령이 도는 중에 온 SIGINT·SIGTERM 은 130. 서버를 기다릴 때, 코드 입력을 기다릴 때, FIFO 인 설정 파일이나 `@file` 을 읽을 때, 아무도 안 읽는 표준 출력·오류에 쓸 때 모두. 명령이 1초 안에 스스로 끝나면 그 오류를 찍고, 아니면 두고 끝낸다. 오류를 찍는 동안 온 신호도 130 이다 (코드는 찍은 뒤에 정함). 명령이 돌기 전(`help`, 사용법, 모르는 명령)과 `adapter-test` 는 신호를 안 가로챈다: OS 가 끝내서 셸에 SIGINT 는 130, SIGTERM 은 143.
- `cli-exit-codes`: 틀린 코드 1 과 `pairing_code_invalid`, 끊긴 기기 3 과 `unauthenticated`, 연결 없음 3, 서버 꺼짐 4, 루프백이 아닌 `http://` 를 `--allow-http` 없이 2. 4 뒤에 다시 하면: `device revoke` 는 같은 결과, `device pair` 는 새 코드(잃은 코드도 만료까지 유효), `connect` 는 같은 코드로 다시 하지 말고 안내대로 새 코드로 (서버에 닿지도 못한 경우는 안내 없음), `abort` 는 같은 결과.

## How to get to it (user POV)

`factory connect http://<api> --name laptop` 후 `factory device …`. 파드 안에서는 러너가 준 두 환경변수로 같은 명령.

## Driving it with fv

`$fv cli NAME ARGS…` 는 `$FV_DIR/bin/factory` 를 `FACTORY_CONFIG=$FV_DIR/cli/NAME.json` 로, 파드 변수 없이 부른다. 코드는 표준 입력으로만 준다 (`--code` 는 `ps` 에 보여서 거절).

Preconditions: `$fv doctor` exit 0. `api=http://$FV_API` (`. $FV_DIR/state.env`).

- **연결.** `$fv code | $fv cli laptop connect $api --name laptop` 이 `connected to $api as dv_… (laptop)`. `stat -c %a $FV_DIR/cli/laptop.json` 이 `600`, `$FV_DIR/cli` 가 `700`.
- **기기.** `$fv cli laptop device ls` 에 `this device`. `code=$($fv cli laptop device pair | sed -n 's/^code: *//p')`, `printf '%s\n' "$code" | $fv cli phone connect $api --name phone --json | jq -r .id` 가 `dv_…`. `$fv cli phone device ls --json | jq -r '[.devices[].name]|join(",")'` 가 `verify,laptop,phone`.
- **해지.** `$fv cli laptop device revoke <phone id>` 가 `revoked <id>`. 그 뒤 `$fv cli phone device ls` 가 exit 3, 표준 오류 `factory: unauthenticated: …`.
- **거절.** `echo AAAA-AAAA | $fv cli wrong connect $api` 가 exit 1 과 `factory: pairing_code_invalid: …`, `$FV_DIR/cli/wrong.json` 없음. `$fv cli nobody device ls` 가 3. 서버가 없는 주소의 연결 파일(`{"server":"http://127.0.0.1:1","token":"t"}`)로 `device ls` 가 4. `$fv cli laptop connect http://192.0.2.1:8080` 이 2.
- **에이전트.** `$fv cli laptop agent create cli-lead --harness pi --model m1` 첫 줄이 `ag_… cli-lead`. `agent create cli-kid --parent cli-lead` 뒤 `agent ls` 의 NAME 칸이 `  cli-kid`. `agent set cli-lead --model m2` 에 `model m2`, `agent ls --json` 의 모델이 `m2`. 플래그 없는 `agent set cli-lead` 는 2. `--instructions @파일` 뒤 지시문이 파일 내용 그대로. 다른 부모 밑에 `cli-kid` 를 하나 더 만들면 `agent set cli-kid --model m3` 이 1 이고 표준 오류에 두 id. `agent set cli-nope …` 과 없는 id 인 `agent set ag_nope …` 은 1 과 `factory: not_found: ` (`ag_` 뒤에 한 글자 이상이면 id 로만 찾고, 표준 오류가 id 로 읽었다고 말한다).
- **중단.** 러너 없는 `cli-lead` 에 `t=$($fv ask <cli-lead id> hi | jq -r .id)`, `$fv cli laptop abort $t` 가 `$t aborted`, 한 번 더 해도 같고, `--json | jq -r .state.outcome` 이 `aborted`. `cli-other` 에 `$fv runner <id> -step-wait 5s`, `$fv ask`, `$fv stream-until $t step_start` 뒤 `abort` 가 `$t asked to stop, still running`, `$fv wait $t` 가 `aborted`, 다시 `abort` 가 `$t aborted`. 끝난 턴에는 `$t already done (completed)`. `abort tu_nope` 은 1 과 `factory: not_found: `.
- **증거.** transcript 의 `cli …` 줄. 토큰(`jq -r .token $FV_DIR/cli/laptop.json`)이 `evidence/`·`logs/` 어디에도 없다.

## Gotchas

- 서버 답이 온전하지 않으면(빈 토큰, 시각 없는 기기, `[null]`, 16 MiB 넘는 본문, 리다이렉트) 4 이고 연결 파일은 그대로인 것은 `TestExitCodes`, `TestABadPairAnswerKeepsTheConnection` 이 원본이다.
- 신호의 130 은 진짜 바이너리로 본다: `TestCtrlCWhileConnectWaits` (SIGINT·SIGTERM), `TestCtrlCWhileAFileIsRead` (FIFO), `TestCtrlCWithStdoutBlocked`, `TestCtrlCWithStderrBlocked`. 오류를 찍는 동안의 신호는 `TestTheCodeIsDecidedAfterPrinting`. `adapter-test` 의 어댑터는 자기 프로세스 그룹이라 터미널의 SIGINT 를 못 받고, `adapter-test` 와 함께 stdin 이 닫혀서 끝난다 (어댑터 규격, `TestCtrlCDuringAdapterTest`). stdin 을 안 보는 어댑터는 남는다. 신호 뒤 1초 안에 안 끝난 명령의 읽기·쓰기는 프로세스가 끝나며 버려진다: 그때까지 서버에 한 일은 남는다.
- 취소된 context 의 130 과 프록시의 HTML 답(4), 저장 중 죽어도 옛 파일이 온전함, 환경변수 쌍이 파일보다 먼저이고 하나만 있으면 오류인 것은 `go test ./cmd/factory` (`TestInterrupted`, `TestExitCodes`, `TestSaveConnKeepsTheOldFileOnACrash`, `TestConnectionFromTheEnvironment`) 가 원본이다.
- 지운 에이전트에 `agent set` 이 1 `refused/agent_deleted` 인 것, `--pod`·`--spawn-*` 하나만·없는 `@파일` 이 2 인 것, 온전하지 않은 `Agent`·`AgentList` 가 4 인 것은 `TestAgentCreateListSet`, `TestExitCodes` 가 원본이다 (selftest 에는 에이전트를 지우는 길이 없다).
- 서버의 답은 `readAnswer` 한 길로만 읽는다: 잘못된 UTF-8, CLI 가 읽는 부분의 짝 없는 서로게이트·중복 키·대소문자만 다른 키, 빠지거나 null 인 필수 필드, `retry_after_s` 없는 `pairing_locked`, `reason` 없는 `refused` 면 4 (`TestReadAnswer`, `TestEveryWriteRefusesAnAnswerThatIsNotText`, `TestPairingLockedNeedsItsWait`, `TestRefusedNeedsItsReason`). 기록의 payload(어댑터 원문)는 저장된 그대로 넘긴다 (`TestARawPayloadPassesAsStored`). CLI 는 온전하고 요청과 맞는 답을 믿는다: 상대가 일을 실제로 했는지는 약속하지 않는다 (rationale 4-7).
- `connect` 는 표준 입력이 터미널일 때만 `pairing code: ` 를 묻는다.
- `cmd/factory` 가 `internal/*` 를 import 하면 `go test ./internal/archtest` 가 실패한다.
