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

읽기만 한다: transcript, 인증 파일, 기록을 안 바꾼다. 우리 factoryd 가 내려가 있으면 토큰을 보내지 않고 `device verify: not checked` 로 exit 1. 토큰 헤더도 `tmp/` 의 제 임시 파일에만 쓰고 지운다(인증 파일이 없어도 안 만든다). 이상하면 먼저 이걸 돈다. 보는 것: 우리가 띄운 factoryd 가 살아 있는지(`$FV_DIR/pids/factoryd` 의 pid), api·runner 포트, `bin/` 의 네 바이너리가 Go 가 지금 checkout 에서 만들 것인지 (`go list` 의 `Stale`: Go 가 넷 각각을 "이 run 의 `bin/` 에 있는 그대로 최신"이라고 말할 때만 `what go would build from the checkout now`, 아니면 Go 의 이유와 함께 `down` 후 `up`. 커밋만 한 것은 다시 빌드할 일이 아니다. `up` 은 checkout 의 복사본(run 의 `tmp/`)에서 `go install` 한다; 디렉터리로 대체한 모듈은 거절. `cmd internal proto` 밑의 링크, 보통 파일 아닌 것, 읽을 수 없는 것은 이름을 대고 exit 2 로 거절한다. 네 바이너리는 이 호스트용만: 다른 `GOOS`/`GOARCH` 도 exit 2. Go 만, cgo 없이 빌드한다 (`CGO_ENABLED=0`, 호출자가 무엇을 줬든): 이 모듈의 패키지에 Go 아닌 소스(어셈블리, 헤더, `.syso`)가 있으면 빌드하는 그 Go 의 답으로 이름을 대고 exit 2. 상대 `TMPDIR`·`GOTMPDIR` 는 부른 곳 기준이라 doctor 도 up 과 같은 곳에서 같은 값으로 부른다. `//go:embed` 가 잡는 디렉터리 안에 run 을 두면 그 run 이 빌드 입력이 되어 doctor 가 rebuild 라 한다), 기기 `verify` 토큰이 통하는지, 러너마다 running 인지 exit 코드. 하나라도 틀리면 exit 1.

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
- `evidence/transcript.md`: 명령마다 한 줄. 누가(`as`) 무엇을 불렀고 상태와 본문(400바이트까지)이 무엇이었는지. 페어링 호출(쿼리를 뗀 경로에 대소문자 상관없이 `pair` 가 든 것: `/api/v1/pair`, `/api/v1/pairings`, `?…` 가 붙어도)의 요청·응답 본문은 안 쓴다: 그 자리에 `(pairing body not written)` 과 상태 코드만 남는다 (오류 코드도 안 쓴다: 서버가 고친 코드가 돌아올 수 있다). 다른 본문은 JSON 으로 읽어 어디에 있든 `token`·`code`·`link` 키(대소문자 무관)를 `(redacted)` 로 바꾼 뒤 자른다. 오류 객체 안도 가리고, `error.code` 하나만 코드 모양(`^[a-z_]{1,64}$`)이면 남긴다. JSON 이 아닌 본문은 길이만. `wait` 의 중간 조회는 안 쓰고 끝 상태만.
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

이 run 이 띄운 것만 멈춘다. 이름으로 죽이지 않는다. `fv` 는 띄우는 것마다 세션을 하나씩 만들고(`setsid`, 없으면 python3 의 `os.setsid`) `pids/NAME` 에 세션 맨 앞 pid 와 그 시작 시각을 적는다. 멈출 때는 그 pid 가 아직 같은 프로세스인지(시작 시각) 확인하고, 그 프로세스·자손·같은 세션의 모든 프로세스(러너가 따로 그룹을 만드는 어댑터 포함)에 SIGTERM 을 보낸 뒤 다 끝날 때까지 기다린다. 15초 넘으면 SIGKILL 하고 그렇게 말한다. 그래도 남으면 기록을 지우지 않고 실패한다: `down` 은 그때 아무것도 안 지운다. 같은 이름으로 다시 띄우기(`follow`, `runner`)는 앞 것을 먼저 이렇게 멈춘다. 프로세스를 띄우거나 멈추는 명령(`follow`, `follow-stop`, `runner*`, `server-*`, `down`)은 run 의 `.lock` 을 잡고 하나씩 돈다(`flock`, 없으면 python3 의 `fcntl.flock`): 같은 이름의 `follow` 둘을 동시에 불러도 curl 은 하나다. 잠금은 fv 가 끝나면 어떻게 끝나든 풀린다. `down` 은 모든 기록을 한꺼번에 멈춘 뒤 `bin/ data/ pods/ devices/ pids/` 와 설정을 지운다(토큰도 같이). `evidence/ logs/ state.env` 는 남는다. `up` 은 Linux 에서 `bin/fvrun` (`internal/fvrun`) 도 다른 바이너리와 같은 복사본·같은 `go install` 로 짓고, `doctor` 도 그것까지 go 에 묻는다. fvrun 은 명령이 도는 동안 run 의 `.fg.lock` 을 함께 잡는다. `down` 은 아직 그 잠금을 안 잡고, `fv cli`·`fv adapter-test` 는 아직 fvrun 을 거치지 않는다. 잠금을 기다리는 시간은 `FV_LOCK_WAIT` 초(1 에서 999999999 까지의 정수, 설정하지 않으면 120. 빈 값을 포함해 그 밖의 값이면 어느 명령도 아무것도 하기 전에 거절). 실패한 시도 뒤에도 `down` 을 돌려 포트와 프로세스를 남기지 않는다. 증거가 필요 없으면 그때 `rm -rf "$FV_DIR"`.

## Helpers

- `fv` (실행 파일): 위 Launch·Doctor·Drive·Cleanup 의 모든 명령. 인자 없이 부르면 명령 목록.
- `stage0` (실행 파일): 단계 0 의 확인 4개. `stage0 render` 는 클러스터 없이 차트와 환경이 옆에 넣는 매니페스트(확인 3, 4(가)), `stage0 cluster` 는 서버를 설치한 클러스터에서(확인 1, 2, 4(나)·(다)). 환경 값(값 파일, 노드·API 주소)은 레포 밖에서 인자와 환경 변수로 받는다. `fv` 의 run 과 상관없다. [features/stage0.md](features/stage0.md).
- `stage3` (실행 파일): 단계 3 의 확인. `stage3 kind` 는 kind 클러스터에 차트를 설치하고 서버가 띄우는 에이전트 파드를 본다(rationale 7절 kind 열). `stage3 cluster` 는 실제 클러스터 열의 자리(지금은 `못함`). 환경 값(kubeconfig, 이미지, RuntimeClass)은 레포 밖에서 환경 변수로 받는다. [features/stage3.md](features/stage3.md).
- `selftest` (실행 파일): `features/` 의 여정을 적힌 그대로 한 run 에서 돌고, 각 파일이 말하는 끝 상태를 확인한다. `guards` 는 `fv` 자체를 본다: 쓰던 디렉터리 거절, 같은 이름 Follow 다시 열기와 동시에 열기, 페어링 코드(쿼리 붙은 경로 포함)·토큰이 증거에 없음, 명령행의 코드 거절, 동시 호출, 같은 턴의 스트림 둘을 동시에(커서 달리), 없는 턴의 스트림·blob·record 실패, 서버가 내려가고 포트를 남이 잡았을 때 아무것도 안 보냄, 공백이 든 run 경로, 환경 변수와 `.curlrc` 의 프록시를 안 탐, 못 만드는 캡처 파일은 오류, 재시작 중의 호출은 기다림, 열린 스트림이 멈춤을 안 붙잡음, `doctor` 가 아무 파일도 안 바꿈(인증 파일이 없을 때도), 오류 객체 안의 가림, 실패한 검사의 출력에서 토큰 가림(이 run 의 기기 토큰도: 파일로 읽고 명령행에 안 올림, 합성 토큰으로 `grep` 등의 인자를 적어 확인), 두 번째 페어링(400 과 오류 본문, 응답은 바이트 그대로 엄격한 JSON 으로: NUL·NaN 거절; fv 의 stderr 는 `tmp/` 에 두고 지우며 증거엔 상태 줄만), 포트를 뺏긴 `up` 의 실패와 정리, 페어링 뒤 준비 확인이 실패한 `up` 의 즉시 정리, 같은 디렉터리의 `up` 둘, 레포 루트가 아닌 곳에서 상대 경로로 연 run, python3 세션 길(`FV_NO_SETSID=1`)의 `down`, 공백과 `&` 가 든 `runner-again --spool` 경로(줄바꿈이 든 경로는 아무것도 바꾸기 전에 거절), 여정 검사 자체(조회가 실패하면 실시간·새 세션 검사도 실패; 서버 기록과 CLI 줄의 대조가 빠진 줄·바뀐 기록·어긋난 시각·`total 0.000s` 를 잡음), fv 에서 바이너리를 돌리는 곳은 `cmd_cli`·`cmd_adapter_test` 뿐(둘 다 앞에서 기다림), fv 가 fvrun 을 부르는 곳은 mains 에 넣는 한 줄뿐, `up` 이 `bin/fvrun` 을 지음, 지은 fvrun 을 직접 돌리면 명령을 띄우고(표식 파일의 pid) `.fg.lock` 을 잡으며 TERM 에 130 으로 명령까지 끝내고 잠금을 놓음(잠금 관찰은 `lock_now` 의 출력과 종료 코드가 둘 다 맞아야 성공하며 `LOCK_NB` 호출은 셸 인용·우회까지 해석해 `lock_now` 밖을 잡음; 함수로 감싼 `9> >(...)` 안에서 subreaper 설정을 확인한 뒤 `GO`·`TERM` 으로 fvrun 을 다루는 python3 감독은 한도가 넘으면 fvrun 과 표식 유무와 무관하게 입양한 모든 자식까지 종료·회수한 뒤 보고하고, 가드는 단조 시계와 `sup.lock` 장벽으로 회수 완료까지 기다림; 파이프를 못 만들면 POSIX 모드에서도 가드가 실패로 보고), `uname -s` 가 실패하거나 빈 이름이면 `up`·`doctor` 는 아무것도 안 하고(셸 구문을 해석하는 린트로 `fv` 가 `uname` 을 실행하는 곳이 `host_os` 하나인지 확인) `down` 은 run 을 그대로 멈춤, `.lock` 이 잡혀 있으면 `FV_LOCK_WAIT=1` 의 `down` 은 flock 길과 python3 길(`FV_NO_FLOCK=1`) 모두 호출자 `FV_NO_FLOCK` 을 지우고 단조 시계 기반 비차단 대기로 돌며 물려받은 `SIGALRM` 무시·차단이 있어도 약 1초 뒤 1 로 끝나고 아무것도 안 지움(동시성·잠금 대기는 `proof/` TLA+ 명세와 `everystate` 로 검증), 너무 긴 `FV_LOCK_WAIT`(2^63)는 잡힌 잠금이 아니라 그 값으로 거절하고 `0` 이나 전각 숫자(`1２`, 이 시스템의 UTF-8 로케일마다)면 `up` 이 아무것도 안 만듦, 다른 시스템의 `up` 은 `bin/fvrun` 을 안 지음(fvrun 을 돌리는 가드도 Linux 에서만), 합계 줄은 `steps N` 으로 시작(`steps broken`·`steps total` 거절). `stage3` 은 `stage3` 의 가드를 가짜 `kubectl` 로 본다(값·kubeconfig 없으면 안 부름, kind 아닌 노드면 `get nodes` 하나 뒤 거절, `cluster` 는 아무것도 안 부르고 `못함`). `stage0` 은 클러스터 없이 `stage0` 스크립트를 본다(가짜 `kubectl`·`helm`·`go`, 예시 주소): `KUBECONFIG` 가 없거나 파일이 아니거나 환경 값이 없으면 `kubectl` 을 안 부르고 실패, 다른 노드면 읽기 하나 뒤 `다른 클러스터`, 맞는 노드면 가드 뒤 모든 호출이 kubeconfig 복사본으로 가고 만든 것만(실행 id 를 단 것만) 지움, 실패한 `exec` 는 "막힘" 이 아님, `render` 의 통과·`hostPort`·runner 로 가는 NodePort·다른 네임스페이스의 같은 이름 서비스·`.json` 의 `List`·`go test` 실패·값 파일 없음·차트·helm 없음. run 을 안 띄운다. 끝나면 `down`, 증거는 남김. 모두 맞으면 exit 0, 없는 이름이면 exit 2.

```
.claude/skills/verify-factory/selftest                # 전부, 로컬에서 약 2분, python3 필요(없으면 exit 2, 시간 제한도 python3 로 해서 `timeout` 은 안 씀)
.claude/skills/verify-factory/selftest abort ask      # 고른 것만: pairing ask follow abort change records cli stage2 adapter guards restarts stage0
```

지도나 `fv` 를 고쳤으면 `selftest` 를 돌려 지도가 아직 참인지 본다. 코드를 고쳤으면 그 기능의 이름으로 돌린다. `selftest` 의 확인은 지도 문장과 하나씩 맞는다: 지도를 고치면 같은 PR 에서 `selftest` 도 고친다.

## Gotchas

- 토큰과 페어링 코드는 이 run 의 factoryd 에만 간다: 요청마다 그 factoryd 가 살아 있고(`pids/factoryd` 와 시작 시각) 그 포트를 듣는 프로세스가 그것인지(`ss`, 없으면 `lsof`) 본 뒤에 보낸다. 아니면 아무것도 안 보내고 실패한다. `ss`·`lsof` 둘 다 없으면 살아 있는지만 본다. 확인부터 연결까지 요청은 `.serve.lock` 을 함께(shared) 잡고, factoryd 를 멈추는 명령(`server-stop`, `server-restart`, `down`)은 그걸 혼자 잡는다: 확인한 뒤 서버가 바뀌는 틈이 없다. `server-restart` 중의 호출은 실패하지 않고 새 서버를 기다린다. 호출은 응답을 읽고 임시 파일을 지운 뒤에 잠금을 놓는다: 그 사이 `down` 이 `tmp/` 를 못 지운다. 스트림은 서버가 답하면(헤더) 잠금을 놓아서 멈춤을 붙잡지 않는다. curl 은 `-q`(`.curlrc` 안 읽음)와 `--noproxy '*'` 로 확인한 루프백 주소에 바로 붙는다: 환경의 프록시로 토큰이 안 샌다.
- 필요한 것: `go` (go.mod 의 버전), `curl`, `jq` (1.6 이상, `walk`), bash, 그리고 `setsid` 나 `python3` 중 하나(잠금에는 `flock` 이나 `python3`). 없으면 `up` 이 거절한다. `selftest` 는 `python3` 이 꼭 있어야 한다(포트 붙잡기, 재시작 시각 계산): 없으면 확인을 건너뛰지 않고 exit 2. `setsid` 가 없으면(macOS) python3 로 세션을 만든다: Linux 에서 `FV_NO_SETSID=1` 로 그 길을 돌릴 수 있다(`selftest guards`). `flock` 이 없으면 python3 로 잠근다: Linux 에서 `FV_NO_FLOCK=1` 로 그 길을 돌릴 수 있다(`selftest guards`). `FV_SELFTEST_BASH32=<bash 3.2 실행 파일>` 을 주면 `guards` 가 잠금 파일·시작 문을 못 여는 `fv` 를 그 bash 로도 돌린다(안 주면 그 셋만 skip). macOS 의 `ps` 는 세션 id 를 못 보여서 자손만 따라간다: 러너를 SIGKILL 하면 그 어댑터는 누구의 자손도 아니게 되고, 표준 입력이 닫혀 스스로 끝난다(규격). macOS 에서는 돌려 보지 않았다.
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
