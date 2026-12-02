---
name: verify-factory
description: Drive a real factory stack (factoryd serve, factoryd pair and pod-run, factory-runner with the fake adapter) over its HTTP API the way a person does, and capture evidence. Use it to prove a change to factoryd, the API, the gateway, the control loop, the runner, or the adapter protocol works end to end (ask, stream, Follow, reading records back, abort, changing an agent, pairing, revoke, restarts), or to reproduce an e2e (E1–E18) failure by hand. Local only; needs go, curl, jq, bash. Also stage 0's four checks on the cluster the server is installed on (Kata, helm install, Ingress TLS, runner port closed) with the stage0 script; the environment's values come from outside the repository.
---

# factory 검증 (verify-factory)

진짜 프로세스를 띄워 사람이 쓰는 길로 증명한다: 운영자가 `factoryd pair` 로 코드를 받고, 기기가 `POST /api/v1/pair` 로 토큰을 받고, 그 토큰으로 에이전트를 만들고 메시지를 보내고 스트림을 읽는다. 파드는 단계 2 라서 `factoryd pod-run` 으로 손으로 띄우고, 그 설정으로 `factory-runner -- fakeadapter` 를 돌린다. 가짜 어댑터는 어댑터 규격(`proto/adapter/SPEC.md`) 경계 뒤의 진짜 하네스를 대신한다. 그 밖은 흉내 내지 않는다.

도구는 이 디렉터리의 `fv` 하나다. 레포 안 어디서든 `.claude/skills/verify-factory/fv` 로 부른다. 아래에서는 `fv=.claude/skills/verify-factory/fv` 로 줄여 쓴다.

자동 증명은 따로 있다: `go test ./e2e` 가 같은 길을 E1–E18 로 돈다. 이 스킬은 (1) 바뀐 동작을 사람 눈으로 한 번 더 보고 증거를 남길 때, (2) e2e 실패를 손으로 재현할 때 쓴다. 무엇이 어느 시나리오로 증명되는지는 [features/README.md](features/README.md) 의 표가 원본이다.

## Launch

```
fv=.claude/skills/verify-factory/fv
out=$($fv up) && eval "$out"   # 또는 $fv up /tmp/my-run (없는 경로나 빈 디렉터리만)
```

`eval "$($fv up)"` 로 쓰지 마라: `up` 이 실패해도 `eval` 은 성공하고, 셸에 남은 옛 `FV_DIR` 로 다음 명령이 이어진다. `up` 이 성공했을 때만 `eval` 한다.

- run 디렉터리: 인자가 없으면 `mktemp -d` 로 새로 만든다. 경로를 주면 없거나 비어 있어야 한다: 파일이 있으면 거절한다(`down` 이 그 안을 지우니까). 상대 경로는 부른 곳 기준이고, `up` 이 바로 절대 경로로 바꿔 내놓는다. `up` 은 `.fv-run` 표식을 없을 때만 만들어(`set -C`, O_EXCL) 디렉터리를 차지한다: 같은 빈 디렉터리에 `up` 둘이 붙으면 하나만 차지하고, 다른 하나는 아무것도 안 건드리고 실패한다. 다른 명령과 `down` 은 표식이 있는 디렉터리에만 붙는다.
- `up` 이 중간에 실패하면(빌드, 포트, 페어링) 스스로 띄운 것을 멈추고 `down` 이 지우는 것을 지운 뒤 exit 1, stdout 은 비어 있다. `logs/`·`evidence/` 는 남는다. 그래도 남은 게 있으면 `FV_DIR=그경로 $fv down`: `down` 은 표식만 있으면(끝나지 않은 run 도) 정리한다. 다른 명령은 끝난 run 에만 붙는다: `state.env` 는 기기 `verify` 의 페어링과 `GET /api/v1/devices` 가 된 뒤에야 쓴다.

- 이 checkout 에서 `factoryd`·`factory-runner`·`fakeadapter`·`factory` 를 `$FV_DIR/bin` 에 빌드한다.
- 빈 데이터 디렉터리에서 `factoryd serve` 를 띄운다. 포트는 factoryd 가 `127.0.0.1:0` 으로 고르고, stderr 의 `factoryd: api on …`·`factoryd: runner port on …` 줄에서 읽는다. 그래서 여러 run 을 동시에 띄워도 안 부딪친다. 포트를 정하려면 `FV_API_PORT=… FV_RUNNER_PORT=…`.
- 준비 = 쓸 수 있음: 기기 `verify` 를 페어링하고 그 토큰으로 `GET /api/v1/devices` 가 200 이어야 `up` 이 끝난다. 끝나면 stderr 에 `fv: up: api …, runner port …, rev …, device verify`, stdout 에 `export FV_DIR=…` (경로는 셸 인용: 공백이 든 경로도 된다).
- DB 마이그레이션은 `store.Open` 이 한다. 시드 데이터는 없다: 에이전트는 각 여정이 `fv spawn` 으로 만든다.
- 이후 모든 명령은 `$FV_DIR` 의 run 에 붙는다. 다른 셸에서 이어가려면 `export FV_DIR=…` 만 하면 된다.

## Doctor

```
$fv doctor
```

읽기만 한다: transcript, 인증 파일, 기록을 안 바꾼다. 우리 factoryd 가 내려가 있으면 토큰을 보내지 않고 `device verify: not checked` 로 exit 1. 토큰 헤더도 `tmp/` 의 제 임시 파일에만 쓰고 지운다(인증 파일이 없어도 안 만든다). 이상하면 먼저 이걸 돈다. 보는 것: 우리가 띄운 factoryd 가 살아 있는지(`$FV_DIR/pids/factoryd` 의 pid), api·runner 포트, 빌드한 커밋과 지금 checkout 이 같은지(다르면 `down` 후 `up`), 기기 `verify` 토큰이 통하는지, 러너마다 running 인지 exit 코드. 하나라도 틀리면 exit 1.

`$FV_DIR` 가 없는 run, 남이 띄운 factoryd 에는 붙지 마라. `fv` 는 자기가 띄운 pid 만 안다.

## Drive

명령마다 사람이 하는 일 하나다. 앞에 `--as NAME` (그 기기 토큰) 이나 `--as pod:AGENT` (그 에이전트의 파드 토큰), `--runner-port` (api 포트 대신 runner 포트로) 를 붙일 수 있다. 기본은 `--as verify`. HTTP 상태는 stderr 에 `HTTP 201` 처럼, 본문은 stdout 에 나온다. 2xx 가 아니면 exit 1.

| 사람이 하는 일 | 명령 | 끝 상태 |
|---|---|---|
| 기기 페어링 | `$fv pair phone` | 기기 id `dv_…` 출력, `$FV_DIR/devices/phone.token` |
| 코드만 받기 | `$fv code` | `XXXX-XXXX` (아직 안 씀) |
| 에이전트 만들기 | `ag=$($fv spawn lead)` | `ag_…` (harness pi, standing, on_demand) |
| 파드 띄우기 | `$fv runner $ag [-step-wait 2s] [-break MODE]` | 새 pod run `pr_…` 출력, 러너가 백그라운드로 돎. 뒤 인자는 fakeadapter 플래그 |
| 메시지 보내기 | `t=$($fv ask $ag "hi" [--key K] [--new] \| jq -r .id)` | 201 새 턴, 같은 key 다시면 200 같은 턴 |
| 턴 스트림 | `$fv stream $t [LAST_ID]` | 기록 한 줄씩 (`id type source seq 상태 turn`). 서버가 닫아야 exit 0 |
| 턴의 기록 전체 | `$fv record $t context` (type 없으면 전부) | 그 type 의 기록마다 JSON 한 줄 (payload, `pod_run` 포함). 서버가 닫아야 exit 0 |
| 턴 중간까지 | `$fv stream-until $t step_start [초]` | 그 type 의 기록이 보일 때까지 |
| 끝날 때까지 | `$fv wait $t [초]` | `{"type":"done","outcome":…}` |
| 턴 보기 | `$fv turn $t` | 턴 JSON |
| 중단 | `$fv abort $t` | 200, 그 순간의 턴 (Running 이면 아직 running) |
| Follow 열기 | `$fv --as phone follow ph turn_input,turn_state [LAST_ID]` | 백그라운드로 열림 |
| Follow 보기 / 닫기 | `$fv follow-show ph` / `$fv follow-stop ph` | 받은 기록, `(open)` 또는 `(closed: curl exit N)` |
| 기기 해지 | `$fv revoke phone` | 204 |
| 에이전트 바꾸기 | `$fv call PATCH /api/v1/agents/$ag '{"model":"m2"}'` (`instructions` 도) | 200, 바뀐 에이전트. 같은 값이면 200 이고 기록 없음 |
| 아무 호출 | `$fv call GET /api/v1/agents`, 본문은 `$fv call POST PATH '{…}'` 또는 stdin 으로 `… \| $fv call POST PATH -` | 본문. 페어링 코드가 든 본문은 stdin 으로만(명령행이면 거절: `ps` 에 보임) |
| 서버 죽였다 살리기 | `$fv server-restart [KILL\|TERM] [내려 둘 초]` | 같은 포트로 다시 뜸 |
| 서버 멈추기 | `$fv server-stop [TERM\|KILL]` | 걸린 초 |
| 러너 죽이기 / 다시 | `$fv runner-kill $ag` / `$fv runner-again $ag [--spool DIR]` | `running` 또는 `exited N` |
| 러너 멈춰 두기 / 풀기 | `$fv runner-pause $ag` / `$fv runner-resume $ag` | SIGSTOP / SIGCONT: 연결은 열린 채 아무것도 안 읽음 |
| blob 확인 | `$fv blob $t` | 턴 기록이 가리키는 sha256 마다 서버가 가졌는지, 해시 맞는지 |
| CLI 로 | `$fv code \| $fv cli laptop connect http://$FV_API`, `$fv cli laptop device ls`, `$fv cli laptop agent ls` | `factory` 바이너리의 출력과 exit 코드. 연결 파일은 `$FV_DIR/cli/laptop.json`. 코드는 표준 입력으로만 |
| 어댑터 규격 | `$fv adapter-test [-- FAKEADAPTER 플래그]` | `PASS …` 또는 `N violation(s)` |
| 로그 | `$fv log` / `$fv log runner-$ag` | factoryd / 러너 로그 |

`fv cli` 와 `fv adapter-test` 는 앞에서 돈다: `fv` 가 `bin/fvrun` (`internal/fvrun`, Linux 만) 이 되어(`exec`, 사이에 셸 없음) `factory` 를 띄운다 (Shared `factory-arch/factory/2026-12-01-fv-foreground`). 그래서:

- 기한: `FV_CLI_MAX` (기본 60초), `FV_ADAPTER_TEST_MAX` (기본 600초). 넘으면 124.
- 부르는 쪽이 가진 pid 가 곧 fvrun 이다. INT·TERM·HUP·QUIT 이면 130, KILL 이면 커널이 `factory` 를 끝낸다.
- 돌아왔을 때 `factory` 가 띄운 것은 하나도 안 남는다 (`adapter-test` 의 어댑터도). 아니면 123 이고 표준 오류가 무엇인지 말한다.
- 아무것도 안 돌았으면 125: run 이 내려갔거나 내려가는 중이거나, Linux 가 아니어서 `bin/fvrun` 이 없거나, `bin/fvrun` 의 `exec` 이 실패했거나, 명령이 시스템 한도(인자와 환경의 합, 인자 하나의 길이)를 넘을 때 (fvrun 이 `argument list too long: ran nothing` 이라고 말한다). fv 는 fvrun 이 받을 것을 모두 `$FV_DIR/tmp` 의 파일에 적어 디스크립터 5 로 넘기고(`fvrun -args 5`), 연 뒤 이름을 지운다: fvrun 의 실행은 명령보다 작아서 먼저 한도에 걸리지 않는다. 그 파일을 못 쓰면(디스크가 참) 125. 인자가 틀리면(`FV_CLI_MAX` 가 0 초과 86400 이하의 수가 아님) 2.
- 출력: `fv cli` 의 표준 출력은 그대로 흐르고, 표준 오류는 끝난 뒤에 보여 준다. `fv adapter-test` 는 반대로 표준 출력을 끝난 뒤에 보여 준다. 나중에 보여 주는 줄기의 마지막 줄이 transcript 에 들어간다.
- `FV_NOTE=0` 이면 transcript 줄이 없고 두 줄기 다 그대로 흐른다. 비었거나 다른 값이면 줄을 쓴다. `fv` 의 `noting` 이 정하는 한 규칙이다 (fvrun 은 환경 변수를 안 읽는다). 줄의 명령 부분은 4096 자에서 자른다: 읽을 수 있는 한 줄로 둔다. 기록 줄은 명령이 도는지에 영향이 없다 (한도의 가장자리에서 `FV_NOTE=0` 과 같은 코드).
- 줄을 쓸 때(기본) 나중에 보여 줄 줄기는 `$FV_DIR/tmp` 의 이름 없는 파일(`O_TMPFILE`)에 받는다. 그것을 못 만드는 파일 시스템이면 125, 아무것도 안 돈다 (`FV_NOTE=0` 이면 상관없다). tmpfs·ext4·xfs·btrfs 는 된다.

여정 하나 (E1 + E10, 2분 안):

```
out=$($fv up) && eval "$out"
ag=$($fv spawn lead)
$fv runner $ag -step-wait 1s
t=$($fv ask $ag "code word is plum" --key k1 | jq -r .id)
$fv stream $t                     # turn_input, turn_state queued/running, context, step…, turn_end, turn_state done/completed
$fv runner $ag -step-wait 5s      # 새 pod run, 느린 어댑터
t=$($fv ask $ag hi | jq -r .id)
$fv stream-until $t step_start
$fv abort $t | jq -c .state       # {"type":"running",…}
$fv wait $t                       # outcome aborted, 5초 스텝을 안 기다림
$fv down
```

## Evidence

- 위치: `$FV_DIR/evidence/` 와 `$FV_DIR/logs/`. `down` 뒤에도 남는다. 기본 `$FV_DIR` 는 `${TMPDIR:-/tmp}/factory-verify-XXXXXX`.
- `evidence/transcript.md`: 명령마다 한 줄. 누가(`as`) 무엇을 불렀고 상태와 본문(400바이트까지)이 무엇이었는지. 페어링 호출(쿼리를 뗀 경로에 대소문자 상관없이 `pair` 가 든 것: `/api/v1/pair`, `/api/v1/pairings`, `?…` 가 붙어도)의 요청·응답 본문은 안 쓰고 오류 코드만 쓴다. 다른 본문은 JSON 으로 읽어 어디에 있든 `token`·`code`·`link` 키(대소문자 무관)를 `(redacted)` 로 바꾼 뒤 자른다. 오류 객체 안도 가리고, `error.code` 하나만 코드 모양(`^[a-z_]{1,64}$`)이면 남긴다. JSON 이 아닌 본문은 길이만. `wait` 의 중간 조회는 안 쓰고 끝 상태만.
- 비밀은 명령행에 안 둔다: 기기·파드 토큰은 `curl -H @파일`, 파드 설정은 환경, 페어링 코드와 요청 본문은 stdin.
- `evidence/streams/*.sse` 와 `*.sse.head`: 스트림과 Follow 의 날 SSE 와 응답 헤더. `stream` 은 부를 때마다 새 파일(`TURN.1.sse`, `TURN.2.sse` …)을 O_EXCL 로 만들어 차지한다: 동시에 부른 스트림 둘도 파일이 따로다. 스트림은 HTTP 200 과 `text/event-stream` 일 때만 성공이다: 없는 턴의 404 는 실패로 끝난다.
- `logs/factoryd.log`, `logs/runner-AGENT.log`: 프로세스의 stdout·stderr.

증명 기준:

- 사람의 길로만: 기기 토큰으로 공개 API, 운영자 명령(`factoryd pair`, `pod-run`). DB 를 직접 읽거나 쓰지 않는다. 테스트 전용 길은 없다.
- 행동과 결과를 둘 다: 보낸 요청(transcript)과 그 뒤 상태(턴 JSON, 스트림 기록)를 같이 낸다. "200 이 왔다" 만으로는 증명이 아니다. 두 번째 보기로 확인한다: 중단은 `abort` 의 답이 아니라 `wait` 의 outcome 과 스트림의 `turn_end` 로.
- 부수 효과도: 대화가 이어졌는지는 다음 턴의 `final_text` 로(가짜 어댑터는 세션이 본 입력을 다 나열한다), blob 은 `fv blob` 으로 서버 디스크에, 러너 종료는 exit 코드로.
- 흉내는 어댑터 하나뿐이다. 그건 규격 경계라 괜찮다. 진짜 pi 하네스(`harness/pi`, Node)는 이 스킬이 안 돈다.
- 보고에는 run 디렉터리, 지도의 feature id(예: `turns-abort`), 쓴 명령, 증거 파일 경로를 적는다. 못 돈 길은 못 돈 이유와 함께 적고, 다른 길로 돈 것을 그 길로 돈 것처럼 적지 않는다.

## Cleanup

```
$fv down
```

이 run 이 띄운 것만 멈춘다. 이름으로 죽이지 않는다. `fv` 는 띄우는 것마다 세션을 하나씩 만들고(`setsid`, 없으면 python3 의 `os.setsid`) `pids/NAME` 에 세션 맨 앞 pid 와 그 시작 시각을 적는다. 멈출 때는 그 pid 가 아직 같은 프로세스인지(시작 시각) 확인하고, 그 프로세스·자손·같은 세션의 모든 프로세스(러너가 따로 그룹을 만드는 어댑터 포함)에 SIGTERM 을 보낸 뒤 다 끝날 때까지 기다린다. 15초 넘으면 SIGKILL 하고 그렇게 말한다. 그래도 남으면 기록을 지우지 않고 실패한다: `down` 은 그때 아무것도 안 지운다. 같은 이름으로 다시 띄우기(`follow`, `runner`)는 앞 것을 먼저 이렇게 멈춘다. 프로세스를 띄우거나 멈추는 명령(`follow`, `follow-stop`, `runner*`, `server-*`, `down`)은 run 의 `.lock` 을 잡고 하나씩 돈다(`flock`, 없으면 python3 의 `fcntl.flock`): 같은 이름의 `follow` 둘을 동시에 불러도 curl 은 하나다. 잠금은 fv 가 끝나면 어떻게 끝나든 풀린다. `down` 은 모든 기록을 한꺼번에 멈춘 뒤 `bin/ data/ pods/ devices/ pids/` 와 설정을 지운다(토큰도 같이). `evidence/ logs/ state.env` 는 남는다. `down` 은 도는 `fv cli`·`fv adapter-test` 를 끝내지 않고 기다린다(그것들의 기한이 늦어도 끝낸다): 먼저 `.fg.gate` 를, 다음 `.fg.lock` 을 혼자 잡는다. 전경 명령은 `.fg.lock` 을 함께 잡고, 잡는 동안만 `.fg.gate` 를 지난다. 그래서 새 명령이 계속 들어와도 `down` 이 끝난다. `.fg.lock` 이 `FV_LOCK_WAIT` 초(기본 120) 넘게 잡혀 있으면 `down` 은 실패하고 아무것도 안 지운다. 다시 하면 된다. `down` 뒤의 `fv cli` 는 125 다. 실패한 시도 뒤에도 `down` 을 돌려 포트와 프로세스를 남기지 않는다. 증거가 필요 없으면 그때 `rm -rf "$FV_DIR"`.

## Helpers

- `fv` (실행 파일): 위 Launch·Doctor·Drive·Cleanup 의 모든 명령. 인자 없이 부르면 명령 목록.
- `stage0` (실행 파일): 단계 0 의 확인 4개. `stage0 render` 는 클러스터 없이 차트와 환경이 옆에 넣는 매니페스트(확인 3, 4(가)), `stage0 cluster` 는 서버를 설치한 클러스터에서(확인 1, 2, 4(나)·(다)). 환경 값(값 파일, 노드·API 주소)은 레포 밖에서 인자와 환경 변수로 받는다. `fv` 의 run 과 상관없다. [features/stage0.md](features/stage0.md).
- `stage3` (실행 파일): 단계 3 의 확인. `stage3 kind` 는 kind 클러스터에 차트를 설치하고 서버가 띄우는 에이전트 파드를 본다(rationale 7절 kind 열). `stage3 cluster` 는 실제 클러스터 열의 자리(지금은 `못함`). 환경 값(kubeconfig, 이미지, RuntimeClass)은 레포 밖에서 환경 변수로 받는다. [features/stage3.md](features/stage3.md).
- `selftest` (실행 파일): `features/` 의 여정을 적힌 그대로 한 run 에서 돌고, 각 파일이 말하는 끝 상태를 확인한다. `guards` 는 `fv` 자체를 본다: 쓰던 디렉터리 거절, 같은 이름 Follow 다시 열기와 동시에 열기, 페어링 코드(쿼리 붙은 경로 포함)·토큰이 증거에 없음, 명령행의 코드 거절, 동시 호출, 같은 턴의 스트림 둘을 동시에(커서 달리), 없는 턴의 스트림·blob·record 실패, 서버가 내려가고 포트를 남이 잡았을 때 아무것도 안 보냄, 공백이 든 run 경로, 환경 변수와 `.curlrc` 의 프록시를 안 탐, 못 만드는 캡처 파일은 오류, 재시작 중의 호출은 기다림, 열린 스트림이 멈춤을 안 붙잡음, `doctor` 가 아무 파일도 안 바꿈(인증 파일이 없을 때도), 오류 객체 안의 가림, 포트를 뺏긴 `up` 의 실패와 정리, 페어링 뒤 준비 확인이 실패한 `up` 의 즉시 정리, 같은 디렉터리의 `up` 둘, 레포 루트가 아닌 곳에서 상대 경로로 연 run, python3 세션 길(`FV_NO_SETSID=1`)의 `down`, 공백과 `&` 가 든 `runner-again --spool` 경로(줄바꿈이 든 경로는 아무것도 바꾸기 전에 거절), 여정 검사 자체(조회가 실패하면 실시간·새 세션 검사도 실패; 서버 기록과 CLI 줄의 대조가 빠진 줄·바뀐 기록·어긋난 시각·`total 0.000s` 를 잡음), fv 에서 바이너리를 돌리는 곳은 `cmd_cli`·`cmd_adapter_test` 뿐(둘 다 `fg` 로 끝나고, `fg` 의 `exec` 는 `fvrun -args 5` 한 줄이고 그 앞에 `set +e`, 뒤에는 실패 종료뿐; `bin/fvrun` 을 쓰는 곳은 `fg`·`cmd_up`, `.fg.gate`·`.fg.lock` 은 `cmd_down` 만), `fv cli` 의 기한(124, 남은 것 없음, transcript 줄)·KILL(`factory` 도 끝나고 잠금이 풀림)·TERM(130, 남은 것 없음), 서버 재시작 중 `cli --help` 가 1초 안에 0 이고 `device ls` 는 4, 답 없는 어댑터의 `adapter-test` 는 기한에 124 이고 어댑터도 끝남, `bin/fvrun` 이 없으면(Linux 가 아닌 척) 125 이고 transcript 줄 없음, `bin/fvrun` 의 exec 이 실패하면(쓰기로 열려 text file busy) 125, 인자로도 환경으로도 그 자리에서 잰 한도의 가장자리와 한 바이트 넘은 곳에서 `FV_NOTE=1` 이 `FV_NOTE=0` 과 같은 코드, 명령의 줄이 가장 긴 `adapter-test` 는 한도를 넘으면 125 `ran nothing`, `tmp/` 에 `fg.*` 가 안 남음, `FV_NOTE` 가 없음·`1`·빈 값·`false` 면 줄을 쓰고 `0` 이면 안 씀, 따로 띄운 run 에서 `.fg.lock` 이 잡혀 있으면 `down` 이 실패하고 아무것도 안 지움, 먼저 돈 CLI 를 기다리고 새 명령이 계속 들어와도 끝남(남은 `factory` 없음, 먼저 돈 CLI 는 124), `down` 뒤 `fv cli` 는 125, 합계 줄은 `steps N` 으로 시작(`steps broken`·`steps total` 거절). `stage3` 은 `stage3` 의 가드를 가짜 `kubectl` 로 본다(값·kubeconfig 없으면 안 부름, kind 아닌 노드면 `get nodes` 하나 뒤 거절, `cluster` 는 아무것도 안 부르고 `못함`). `stage0` 은 클러스터 없이 `stage0` 스크립트를 본다(가짜 `kubectl`·`helm`·`go`, 예시 주소): `KUBECONFIG` 가 없거나 파일이 아니거나 환경 값이 없으면 `kubectl` 을 안 부르고 실패, 다른 노드면 읽기 하나 뒤 `다른 클러스터`, 맞는 노드면 가드 뒤 모든 호출이 kubeconfig 복사본으로 가고 만든 것만(실행 id 를 단 것만) 지움, 실패한 `exec` 는 "막힘" 이 아님, `render` 의 통과·`hostPort`·runner 로 가는 NodePort·다른 네임스페이스의 같은 이름 서비스·`.json` 의 `List`·`go test` 실패·값 파일 없음·차트·helm 없음. run 을 안 띄운다. 끝나면 `down`, 증거는 남김. 모두 맞으면 exit 0, 없는 이름이면 exit 2.

```
.claude/skills/verify-factory/selftest                # 전부, 로컬에서 약 2분, python3 필요(없으면 exit 2, 시간 제한도 python3 로 해서 `timeout` 은 안 씀)
.claude/skills/verify-factory/selftest abort ask      # 고른 것만: pairing ask follow abort change records cli stage2 adapter guards restarts stage0
```

지도나 `fv` 를 고쳤으면 `selftest` 를 돌려 지도가 아직 참인지 본다. 코드를 고쳤으면 그 기능의 이름으로 돌린다. `selftest` 의 확인은 지도 문장과 하나씩 맞는다: 지도를 고치면 같은 PR 에서 `selftest` 도 고친다.

## Gotchas

- 토큰과 페어링 코드는 이 run 의 factoryd 에만 간다: 요청마다 그 factoryd 가 살아 있고(`pids/factoryd` 와 시작 시각) 그 포트를 듣는 프로세스가 그것인지(`ss`, 없으면 `lsof`) 본 뒤에 보낸다. 아니면 아무것도 안 보내고 실패한다. `ss`·`lsof` 둘 다 없으면 살아 있는지만 본다. 확인부터 연결까지 요청은 `.serve.lock` 을 함께(shared) 잡고, factoryd 를 멈추는 명령(`server-stop`, `server-restart`, `down`)은 그걸 혼자 잡는다: 확인한 뒤 서버가 바뀌는 틈이 없다. `server-restart` 중의 호출은 실패하지 않고 새 서버를 기다린다. 호출은 응답을 읽고 임시 파일을 지운 뒤에 잠금을 놓는다: 그 사이 `down` 이 `tmp/` 를 못 지운다. 스트림은 서버가 답하면(헤더) 잠금을 놓아서 멈춤을 붙잡지 않는다. curl 은 `-q`(`.curlrc` 안 읽음)와 `--noproxy '*'` 로 확인한 루프백 주소에 바로 붙는다: 환경의 프록시로 토큰이 안 샌다.
- 필요한 것: `go` (go.mod 의 버전), `curl`, `jq` (1.6 이상, `walk`), bash, 그리고 `setsid` 나 `python3` 중 하나(잠금에는 `flock` 이나 `python3`). 없으면 `up` 이 거절한다. `fv cli`·`fv adapter-test` 는 Linux 에서만 돈다 (`bin/fvrun`: subreaper, 부모가 죽을 때의 신호, pidfd 5.3+, `/proc`). 다른 시스템에서는 125 이고, `fv` 의 나머지는 그대로다. `selftest` 는 `python3` 이 꼭 있어야 한다(포트 붙잡기, 재시작 시각 계산): 없으면 확인을 건너뛰지 않고 exit 2. `setsid` 가 없으면(macOS) python3 로 세션을 만든다: Linux 에서 `FV_NO_SETSID=1` 로 그 길을 돌릴 수 있다(`selftest guards`). macOS 의 `ps` 는 세션 id 를 못 보여서 자손만 따라간다: 러너를 SIGKILL 하면 그 어댑터는 누구의 자손도 아니게 되고, 표준 입력이 닫혀 스스로 끝난다(규격). macOS 에서는 돌려 보지 않았다.
- 특정 CI 환경을 가정하지 않는다. self-hosted runner(VM)에서도 로컬에서도 같다. 데이터와 포트는 모두 `$FV_DIR` 와 `127.0.0.1:0` 이라 상주하는 작업 폴더나 캐시와 안 섞인다. Go 빌드 캐시만 공유한다.
- `fv runner` 는 부를 때마다 새 pod run 을 만들고(`factoryd pod-run` 은 옛 run 을 "replaced" 로 끝냄) 그 에이전트의 옛 러너를 죽인다. 같은 run 으로 다시 띄우는 건 `runner-again`.
- `server-restart` 는 같은 포트로 다시 띄운다. 그 사이 다른 프로세스가 포트를 가져가면 `bind` 실패로 멈춘다. e2e(E6)는 소켓을 쥐고 넘겨서 이 경쟁이 없다. 손으로 하는 재현에서만 생기는 일이다.
- 서버가 내려가 있을 때 러너는 SIGTERM 뒤 마지막 전송에 `ExitGrace`(10초)를 주고 끝난다(`internal/runner/runner.go`). 그래서 서버를 멈춘 뒤의 `down` 은 10초쯤 걸린다(`runner-kill` 은 SIGKILL 이라 바로). 정상이다.
- `server-stop TERM` 은 열린 스트림을 서버가 끊어서 Follow 의 curl 이 exit 18 로 끝난다. 정상이다.
- Follow 는 "지금부터" 다. 보낼 것보다 먼저 열어라(`follow` 는 연 뒤 0.3초 기다린다). 지난 것을 보려면 `LAST_ID`.
- 같은 에이전트의 턴은 하나씩 돈다. 앞 턴이 느린 어댑터로 돌고 있으면 다음 턴은 queued 로 기다린다.
- 가짜 어댑터 턴은 기본 0.1초 정도라 중간에 멈추려면 `-step-wait` 를 길게.
- 페어링 코드는 10분, 한 번만.
- `--as pod:AGENT` 는 그 에이전트를 `fv runner` 로 띄운 뒤에만 된다(토큰이 `pods/AGENT/env` 에 있음).

## 지도 고치기

지도(`features/`)는 이 레포의 검증 원본이다. 사용자 길이 바뀌면(새 API, 새 명령, 바뀐 상태) 같은 PR 에서 그 feature 파일과 README 의 표를 고친다. 지도가 코드와 맞는지 주기적으로 보려면 `$pstack-maintain-verification-skill`.
