# factory CLI

사람이 자기 PC 에서 `factory` 바이너리로 서버에 붙고 기기를 다루고 기록을 읽는다. 설계는 Shared `2026-11-30-agent-update-cli/cli.md`. 표준 출력은 결과만, 오류는 표준 오류에 `factory: <code>[/<reason>]: <글>` 한 줄, 종료 코드는 0·1·2·3·4·130 여섯 개다. 연결은 `FACTORY_SERVER_URL`·`FACTORY_TOKEN` 둘 다 있으면 그것, 없으면 `FACTORY_CONFIG`(또는 사용자 설정 폴더의 `factory/config.json`) 파일이다.

## Sub-features

- `cli-connect`: `factory connect <url>` 이 코드(표준 입력 한 줄 또는 `--code`)를 토큰으로 바꿔 파일에 저장. 파일 `0600`, 만든 폴더 `0700`. 출력 `connected to <url> as dv_… (<name>)`, `--json` 이면 `Device`. 토큰은 어디에도 안 찍힌다.
- `cli-devices`: `device pair` 는 `code:`·`expires:` 줄 (`--json` 은 `Pairing`), `device ls` 는 표와 `this device`·`revoked <시각>` (`--json` 은 `DeviceList`), `device revoke <id>` 는 `revoked <id>`.
- `cli-audit`: `factory audit [<agent>] [--subtree] [--types a,b] [--after N]` 이 `GET /api/v1/records` 를 `end` 까지 읽어 기록마다 한 줄 (`<id>  <시각>  <source>  <agent|->  <turn|->  <type>  <요약>`), `--json` 이면 `Record` 한 줄씩. 에이전트는 id(목록을 안 읽음, 삭제된 에이전트는 id 로만) 또는 이름(여럿이면 1 과 id 목록). 이름은 살아 있는 에이전트 전체의 JSON 이 256 MiB(268,435,456 바이트) 이하일 때만 찾는다: 지시문이 최대이고 이스케이프가 없으면 약 4,000개, 모든 바이트가 여섯 배가 되면 700개 미만. 넘으면 4 와 "다시 해도 안 된다, id 를 써라" 안내. id 는 `factory audit --types agent_created --json` (에이전트 인자 없음, 목록을 안 읽음, payload 에 이름이 있음) 로 찾는다. 삭제된 에이전트의 id 는 이름 우선 확인 때문에 아직 목록을 읽는다: E3b (`GET /agents?name=`) 가 들어오면 목록 없이 된다. 하위 트리의 소속은 서버가 판단한다: CLI 는 하위 조회의 기록에 에이전트가 있는지만 본다. 재개 안내는 `FACTORY_CONFIG` 를 썼으면 그것도 붙인다. 지시문을 바꾸고 같은 대화에서 다시 물은 뒤 `audit <agent>` 에 `agent_changed  instructions changed (8 → 7 chars)` 와 `context_change  system prompt changed` 가 있다 (E16 을 CLI 로). 쓰기보다 빨리 읽으면 살아 있는 서버에서도 끝난다(페이지마다 그때의 끝까지).
- `cli-exit-codes`: 틀린 코드 1 과 `pairing_code_invalid`, 끊긴 기기 3 과 `unauthenticated`, 연결 없음 3, 서버 꺼짐 4, 루프백이 아닌 `http://` 를 `--allow-http` 없이 2. 4 뒤에 다시 하면: `device revoke` 는 같은 결과, `device pair` 는 새 코드(잃은 코드도 만료까지 유효), `connect` 는 같은 코드로 다시 하지 말고 안내대로 새 코드로 (서버에 닿지도 못한 경우는 안내 없음).

## How to get to it (user POV)

`factory connect http://<api> --name laptop` 후 `factory device …`. 파드 안에서는 러너가 준 두 환경변수로 같은 명령.

## Driving it with fv

`$fv cli NAME ARGS…` 는 `$FV_DIR/bin/factory` 를 `FACTORY_CONFIG=$FV_DIR/cli/NAME.json` 로, 파드 변수 없이 부른다. 코드는 표준 입력으로만 준다 (`--code` 는 `ps` 에 보여서 거절).

Preconditions: `$fv doctor` exit 0. `api=http://$FV_API` (`. $FV_DIR/state.env`).

- **연결.** `$fv code | $fv cli laptop connect $api --name laptop` 이 `connected to $api as dv_… (laptop)`. `stat -c %a $FV_DIR/cli/laptop.json` 이 `600`, `$FV_DIR/cli` 가 `700`.
- **기기.** `$fv cli laptop device ls` 에 `this device`. `code=$($fv cli laptop device pair | sed -n 's/^code: *//p')`, `printf '%s\n' "$code" | $fv cli phone connect $api --name phone --json | jq -r .id` 가 `dv_…`. `$fv cli phone device ls --json | jq -r '[.devices[].name]|join(",")'` 가 `verify,laptop,phone`.
- **해지.** `$fv cli laptop device revoke <phone id>` 가 `revoked <id>`. 그 뒤 `$fv cli phone device ls` 가 exit 3, 표준 오류 `factory: unauthenticated: …`.
- **거절.** `echo AAAA-AAAA | $fv cli wrong connect $api` 가 exit 1 과 `factory: pairing_code_invalid: …`, `$FV_DIR/cli/wrong.json` 없음. `$fv cli nobody device ls` 가 3. 서버가 없는 주소의 연결 파일(`{"server":"http://127.0.0.1:1","token":"t"}`)로 `device ls` 가 4. `$fv cli laptop connect http://192.0.2.1:8080` 이 2.
- **감사.** `ag=$($fv spawn auditee)`, `$fv runner $ag`, `ask` 한 번 → `$fv call PATCH /api/v1/agents/$ag '{"instructions":"be long"}'` → `ask` 한 번 (둘 다 `wait`). `$fv cli laptop audit auditee` 에 `… $ag  -  agent_changed  instructions changed (8 → 7 chars)` 와 `… $ag  tu_…  context_change  system prompt changed` 가 있고 넷째 칸은 모두 `$ag`. `--types agent_changed,context_change --json | jq -r .type` 이 두 줄. `--after <첫 줄 id>` 는 한 줄 적다. `$fv cli laptop audit --types device_paired` 에 `server  -  -  device_paired`. `$fv cli laptop audit --subtree` 는 2.
- **증거.** transcript 의 `cli …` 줄. 토큰(`jq -r .token $FV_DIR/cli/laptop.json`)이 `evidence/`·`logs/` 어디에도 없다.

## Gotchas

- 서버 답이 온전하지 않으면(빈 토큰, 시각 없는 기기, `[null]`, 16 MiB 넘는 본문, 리다이렉트) 4 이고 연결 파일은 그대로인 것은 `TestExitCodes`, `TestABadPairAnswerKeepsTheConnection` 이 원본이다.
- Ctrl-C(SIGINT)와 SIGTERM 은 아직 가로채지 않는다: OS 가 프로세스를 끝낸다(종료 코드는 신호). 130 으로 바꾸는 것은 따로 들어온다.
- 취소된 context 의 130 과 프록시의 HTML 답(4), 저장 중 죽어도 옛 파일이 온전함, 환경변수 쌍이 파일보다 먼저이고 하나만 있으면 오류인 것은 `go test ./cmd/factory` (`TestInterrupted`, `TestExitCodes`, `TestSaveConnKeepsTheOldFileOnACrash`, `TestConnectionFromTheEnvironment`) 가 원본이다.
- `connect` 는 표준 입력이 터미널일 때만 `pairing code: ` 를 묻는다.
- `audit` 의 페이지가 멈추거나(끝이 아닌데 `next` 가 그대로) 순서가 틀리면 4 이고 끝없이 돌지 않는 것, 중간에 답을 잃으면 찍은 것은 남고 표준 오류가 처음 해석한 에이전트 id 와 `--after` 를 담은 명령을 알려 주는 것, `openapi.yaml` 이 요구하는 필드가 빠진 페이지·기록은 아무것도 안 찍고 4 인 것, 가장 큰 기록(`context_change`, 16 MiB context 둘의 `<` 도구 이름, `api.MaxRecordBytes` 이내)과 그 다음 기록을 읽는 것, 요청한 에이전트·종류가 아닌 기록이 든 페이지는 4 인 것, 단건 GET 이 404 여도 목록의 정확한 id 가 같은 이름보다 먼저인 것, 이름 `.`·`..` 은 목록으로만 찾는 것, 재개 안내가 셸 인용을 하는 것, 에이전트 목록이 16 MiB 를 넘어도 id·이름으로 찾는 것, 기록 5000개 넘게(페이지 500, 서버 구간 4096) 빠짐 없이 끝나는 것, payload 의 줄바꿈·제어 문자가 한 줄을 안 깨는 것은 `go test ./cmd/factory` (`TestAuditAgainstBadAnswers`, `TestAuditTakesOnlyWholeRecords`, `TestAuditReadsTheLargestRecord`, `TestAuditWithALongListOfAgents`, `TestAudit`, `TestRecordLine`) 가 원본이다.
- `cmd/factory` 가 `internal/*` 를 import 하면 `go test ./internal/archtest` 가 실패한다.
