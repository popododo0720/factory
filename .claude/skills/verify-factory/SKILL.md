---
name: verify-factory
description: Drive a real factoryd (factoryd serve, factoryd pair) over its HTTP API the way a person does, and capture evidence. Use it to prove a change to factoryd, the API, pairing, revoke, or server restarts works end to end, or to reproduce an e2e (E1–E14) failure by hand. Local only; needs go, curl, jq, bash.
---

# factory 검증 (verify-factory)

진짜 프로세스를 띄워 사람이 쓰는 길로 증명한다: 운영자가 `factoryd pair` 로 코드를 받고, 기기가 `POST /api/v1/pair` 로 토큰을 받고, 그 토큰으로 공개 API 를 부른다. 아무것도 흉내 내지 않는다. 이 단계의 `fv` 는 run·서버·기기·호출까지다. 파드(`factoryd pod-run` + `factory-runner -- fakeadapter`)와 스트림·Follow 명령은 다음 PR 이 더한다.

도구는 이 디렉터리의 `fv` 하나다. 레포 안 어디서든 `.claude/skills/verify-factory/fv` 로 부른다. 아래에서는 `fv=.claude/skills/verify-factory/fv` 로 줄여 쓴다.

자동 증명은 따로 있다: `go test ./e2e` 가 같은 길을 E1–E14 로 돈다. 이 스킬은 (1) 바뀐 동작을 사람 눈으로 한 번 더 보고 증거를 남길 때, (2) e2e 실패를 손으로 재현할 때 쓴다.

## Launch

```
fv=.claude/skills/verify-factory/fv
out=$($fv up) && eval "$out"   # 또는 $fv up /tmp/my-run (없는 경로나 빈 디렉터리만)
```

`eval "$($fv up)"` 로 쓰지 마라: `up` 이 실패해도 `eval` 은 성공하고, 셸에 남은 옛 `FV_DIR` 로 다음 명령이 이어진다. `up` 이 성공했을 때만 `eval` 한다.

- run 디렉터리: 인자가 없으면 `mktemp -d` 로 새로 만든다. 경로를 주면 없거나 비어 있어야 한다: 파일이 있으면 거절한다(`down` 이 그 안을 지우니까). 상대 경로는 부른 곳 기준이고, `up` 이 바로 절대 경로로 바꿔 내놓는다. `up` 은 `.fv-run` 표식을 없을 때만 만들어(`set -C`, O_EXCL) 디렉터리를 차지한다: 같은 빈 디렉터리에 `up` 둘이 붙으면 하나만 차지하고, 다른 하나는 아무것도 안 건드리고 실패한다. 다른 명령과 `down` 은 표식이 있는 디렉터리에만 붙는다.
- `up` 이 중간에 실패하면(빌드, 포트, 페어링) 스스로 띄운 것을 멈추고 `down` 이 지우는 것을 지운 뒤 exit 1, stdout 은 비어 있다. `logs/`·`evidence/` 는 남는다. 그래도 남은 게 있으면 `FV_DIR=그경로 $fv down`: `down` 은 표식만 있으면(끝나지 않은 run 도) 정리한다. 다른 명령은 끝난 run 에만 붙는다: `state.env` 는 기기 `verify` 의 페어링과 `GET /api/v1/devices` 가 된 뒤에야 쓴다.

- 이 checkout 에서 `factoryd` 를 `$FV_DIR/bin` 에 빌드한다.
- 빈 데이터 디렉터리에서 `factoryd serve` 를 띄운다. 포트는 factoryd 가 `127.0.0.1:0` 으로 고르고, stderr 의 `factoryd: api on …`·`factoryd: runner port on …` 줄에서 읽는다. 그래서 여러 run 을 동시에 띄워도 안 부딪친다. 포트를 정하려면 `FV_API_PORT=… FV_RUNNER_PORT=…`.
- 준비 = 쓸 수 있음: 기기 `verify` 를 페어링하고 그 토큰으로 `GET /api/v1/devices` 가 200 이어야 `up` 이 끝난다. 끝나면 stderr 에 `fv: up: api …, runner port …, rev …, device verify`, stdout 에 `export FV_DIR=…` (경로는 셸 인용: 공백이 든 경로도 된다).
- DB 마이그레이션은 `store.Open` 이 한다. 시드 데이터는 없다.
- 이후 모든 명령은 `$FV_DIR` 의 run 에 붙는다. 다른 셸에서 이어가려면 `export FV_DIR=…` 만 하면 된다.

## Doctor

```
$fv doctor
```

읽기만 한다: transcript, 인증 파일, 기록을 안 바꾼다. 우리 factoryd 가 내려가 있으면 토큰을 보내지 않고 `device verify: not checked` 로 exit 1. 토큰 헤더도 `tmp/` 의 제 임시 파일에만 쓰고 지운다(인증 파일이 없어도 안 만든다). 이상하면 먼저 이걸 돈다. 보는 것: 우리가 띄운 factoryd 가 살아 있는지(`$FV_DIR/pids/factoryd` 의 pid), api·runner 포트, 빌드한 커밋과 지금 checkout 이 같은지(다르면 `down` 후 `up`), 기기 `verify` 토큰이 통하는지. 하나라도 틀리면 exit 1.

`$FV_DIR` 가 없는 run, 남이 띄운 factoryd 에는 붙지 마라. `fv` 는 자기가 띄운 pid 만 안다.

## Drive

명령마다 사람이 하는 일 하나다. 앞에 `--as NAME` (그 기기 토큰, `none` 이면 토큰 없이), `--runner-port` (api 포트 대신 runner 포트로) 를 붙일 수 있다. 기본은 `--as verify`. HTTP 상태는 stderr 에 `HTTP 201` 처럼, 본문은 stdout 에 나온다. 2xx 가 아니면 exit 1.

| 사람이 하는 일 | 명령 | 끝 상태 |
|---|---|---|
| 기기 페어링 | `$fv pair phone` | 기기 id `dv_…` 출력, `$FV_DIR/devices/phone.token` |
| 코드만 받기 | `$fv code` | `XXXX-XXXX` (아직 안 씀) |
| 기기 해지 | `$fv revoke phone` | 204 |
| 아무 호출 | `$fv call GET /api/v1/agents`, 본문은 `$fv call POST PATH '{…}'` 또는 stdin 으로 `… \| $fv call POST PATH -` | 본문. 페어링 코드가 든 본문은 stdin 으로만(명령행이면 거절: `ps` 에 보임) |
| 서버 죽였다 살리기 | `$fv server-restart [KILL\|TERM] [내려 둘 초]` | 같은 포트로 다시 뜸 |
| 서버 멈추기 | `$fv server-stop [TERM\|KILL]` | 걸린 초 |
| 로그 | `$fv log` | factoryd 로그 |

여정 하나 (E7–E9 의 페어링과 해지, 1분 안):

```
out=$($fv up) && eval "$out"
$fv pair phone                        # dv_…
$fv --as phone call GET /api/v1/devices | jq -r '.devices[].name'   # verify, phone
$fv revoke phone                      # HTTP 204
$fv --as phone call GET /api/v1/devices   # HTTP 401
$fv server-restart TERM 1             # 같은 포트로 다시
$fv doctor
$fv down
```

## Evidence

- 위치: `$FV_DIR/evidence/` 와 `$FV_DIR/logs/`. `down` 뒤에도 남는다. 기본 `$FV_DIR` 는 `${TMPDIR:-/tmp}/factory-verify-XXXXXX`.
- `evidence/transcript.md`: 명령마다 한 줄. 누가(`as`) 무엇을 불렀고 상태와 본문(400바이트까지)이 무엇이었는지. 페어링 호출(쿼리를 뗀 경로에 대소문자 상관없이 `pair` 가 든 것: `/api/v1/pair`, `/api/v1/pairings`, `?…` 가 붙어도)의 요청·응답 본문은 안 쓰고 오류 코드만 쓴다. 다른 본문은 JSON 으로 읽어 어디에 있든 `token`·`code`·`link` 키(대소문자 무관)를 `(redacted)` 로 바꾼 뒤 자른다. 오류 객체 안도 가리고, `error.code` 하나만 코드 모양(`^[a-z_]{1,64}$`)이면 남긴다. JSON 이 아닌 본문은 길이만. `wait` 의 중간 조회는 안 쓰고 끝 상태만.
- 비밀은 명령행에 안 둔다: 기기·파드 토큰은 `curl -H @파일`, 파드 설정은 환경, 페어링 코드와 요청 본문은 stdin.
- `logs/factoryd.log`: factoryd 의 stdout·stderr.

증명 기준:

- 사람의 길로만: 기기 토큰으로 공개 API, 운영자 명령(`factoryd pair`). DB 를 직접 읽거나 쓰지 않는다. 테스트 전용 길은 없다.
- 행동과 결과를 둘 다: 보낸 요청(transcript)과 그 뒤 상태를 같이 낸다. "200 이 왔다" 만으로는 증명이 아니다. 두 번째 보기로 확인한다: 해지는 `revoke` 의 204 가 아니라 그 토큰의 다음 호출이 401 인 것으로.
- 보고에는 run 디렉터리, 쓴 명령, 증거 파일 경로를 적는다. 못 돈 길은 못 돈 이유와 함께 적고, 다른 길로 돈 것을 그 길로 돈 것처럼 적지 않는다.

## Cleanup

```
$fv down
```

이 run 이 띄운 것만 멈춘다. 이름으로 죽이지 않는다. `fv` 는 띄우는 것마다 세션을 하나씩 만들고(`setsid`, 없으면 python3 의 `os.setsid`) `pids/NAME` 에 세션 맨 앞 pid 와 그 시작 시각을 적는다. 멈출 때는 그 pid 가 아직 같은 프로세스인지(시작 시각) 확인하고, 그 프로세스·자손·같은 세션의 모든 프로세스에 SIGTERM 을 보낸 뒤 다 끝날 때까지 기다린다. 15초 넘으면 SIGKILL 하고 그렇게 말한다. 그래도 남으면 기록을 지우지 않고 실패한다: `down` 은 그때 아무것도 안 지운다. 프로세스를 띄우거나 멈추는 명령(`server-*`, `down`)은 run 의 `.lock` 을 잡고 하나씩 돈다(`flock`, 없으면 python3 의 `fcntl.flock`). 잠금은 fv 가 끝나면 어떻게 끝나든 풀린다. `down` 은 모든 기록을 한꺼번에 멈춘 뒤 `bin/ data/ pods/ devices/ pids/` 와 설정을 지운다(토큰도 같이). `evidence/ logs/ state.env` 는 남는다. 실패한 시도 뒤에도 `down` 을 돌려 포트와 프로세스를 남기지 않는다. 증거가 필요 없으면 그때 `rm -rf "$FV_DIR"`.

## Helpers

- `fv` (실행 파일): 위 Launch·Doctor·Drive·Cleanup 의 모든 명령. 인자 없이 부르면 명령 목록.
- `selftest` (실행 파일): 한 run 에서 `fv` 자체를 본다(`guards`): 쓰던 디렉터리 거절, 페어링 코드(쿼리 붙은 경로 포함)·토큰이 증거에 없음, 명령행의 코드 거절, 동시 호출, 서버가 내려가고 포트를 남이 잡았을 때 아무것도 안 보냄, 공백이 든 run 경로, 환경 변수와 `.curlrc` 의 프록시를 안 탐, 재시작 중의 호출은 기다림, `doctor` 가 아무 파일도 안 바꿈(인증 파일이 없을 때도), 오류 객체 안의 가림, 포트를 뺏긴 `up` 의 실패와 정리, 페어링 뒤 준비 확인이 실패한 `up` 의 즉시 정리, 같은 디렉터리의 `up` 둘, 레포 루트가 아닌 곳에서 상대 경로로 연 run, python3 세션 길(`FV_NO_SETSID=1`)의 재시작과 `down`. 끝나면 `down`, 증거는 남김. 모두 맞으면 exit 0, 없는 이름이면 exit 2.

```
.claude/skills/verify-factory/selftest                # 로컬에서 약 20초, python3 필요(없으면 exit 2, 시간 제한도 python3 로 해서 `timeout` 은 안 씀)
```

`fv` 를 고쳤으면 `selftest` 를 돌린다.

## Gotchas

- 토큰과 페어링 코드는 이 run 의 factoryd 에만 간다: 요청마다 그 factoryd 가 살아 있고(`pids/factoryd` 와 시작 시각) 그 포트를 듣는 프로세스가 그것인지(`ss`, 없으면 `lsof`) 본 뒤에 보낸다. 아니면 아무것도 안 보내고 실패한다. `ss`·`lsof` 둘 다 없으면 살아 있는지만 본다. 확인부터 연결까지 요청은 `.serve.lock` 을 함께(shared) 잡고, factoryd 를 멈추는 명령(`server-stop`, `server-restart`, `down`)은 그걸 혼자 잡는다: 확인한 뒤 서버가 바뀌는 틈이 없다. `server-restart` 중의 호출은 실패하지 않고 새 서버를 기다린다. 응답을 읽고 임시 파일을 지운 뒤에 잠금을 놓는다: 그 사이 `down` 이 `tmp/` 를 못 지운다. curl 은 `-q`(`.curlrc` 안 읽음)와 `--noproxy '*'` 로 확인한 루프백 주소에 바로 붙는다: 환경의 프록시로 토큰이 안 샌다.
- 필요한 것: `go` (go.mod 의 버전), `curl`, `jq` (1.6 이상, `walk`), bash, 그리고 `setsid` 나 `python3` 중 하나(잠금에는 `flock` 이나 `python3`). 없으면 `up` 이 거절한다. `setsid` 가 없으면(macOS) python3 로 세션을 만든다: Linux 에서 `FV_NO_SETSID=1` 로 그 길을 돌릴 수 있다(`selftest guards`). macOS 의 `ps` 는 세션 id 를 못 보여서 자손만 따라간다. macOS 에서는 돌려 보지 않았다.
- 특정 CI 환경을 가정하지 않는다. self-hosted runner(VM)에서도 로컬에서도 같다. 데이터와 포트는 모두 `$FV_DIR` 와 `127.0.0.1:0` 이라 상주하는 작업 폴더나 캐시와 안 섞인다. Go 빌드 캐시만 공유한다.
- `server-restart` 는 같은 포트로 다시 띄운다. 그 사이 다른 프로세스가 포트를 가져가면 `bind` 실패로 멈춘다. e2e(E6)는 소켓을 쥐고 넘겨서 이 경쟁이 없다. 손으로 하는 재현에서만 생기는 일이다.
- 페어링 코드는 10분, 한 번만.
