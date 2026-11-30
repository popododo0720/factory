# 재시작

서버나 러너가 턴 중간에 죽어도 기록이 안 빠진다. 서버를 다시 띄우면 도는 턴이 끝까지 가고 시각은 러너 것이다. 러너가 다시 뜨면 그 턴은 "runner restarted" 로 failed 이고 다음 턴은 대화를 잇는다. 다른 스풀로 뜬 러너는 아무것도 안 보내고 exit 4 로 멈춘다. SIGTERM 은 열린 스트림이 있어도 바로 멈춘다.

## Sub-features

- `server-restart`: 턴 중간에 factoryd 를 SIGKILL 하고 몇 초 뒤 같은 포트로 띄우면 턴이 completed, 스트림이 한 턴 전체(E6 과 같은 순서: queued·running·done 이 각각 있고 바로 이어 반복된 queued 만 하나로 셈, 어댑터 seq 1–8), 둘째 `step_start`·`turn_end`·턴의 `ended_at` 이 다시 띄우기 전, 두 스텝 사이 약 2초, 턴 3–6초 (E6).
- `server-sigterm`: Follow 가 열려 있어도 SIGTERM 으로 5초 안에 멈춘다 (E6).
- `runner-restart`: 턴 중간에 러너를 죽이고 같은 pod run 으로 다시 띄우면 그 턴은 failed `runner restarted`, `turn_end` 하나, 어댑터 seq 가 1 부터 이어짐, 다음 턴이 앞 입력을 본다 (E12).
- `runner-other-spool`: 같은 pod run 의 러너를 다른 스풀로 띄우면 exit 4, 기록 수가 그대로 (E14).
- `runner-replace`: `factoryd pod-run` 을 다시 하면 옛 run 이 `pod_stopped` reason `replaced` 로 끝나고 새 run 이 턴을 받는다 (`go test -run TestPodRun ./cmd/factoryd`).

## How to get to it (user POV)

- 운영자: factoryd 프로세스 신호(SIGKILL, SIGTERM)와 다시 띄우기, `factoryd pod-run`.
- 파드: `factory-runner` 프로세스가 죽고 다시 뜸 (k8s 의 컨테이너 재시작과 같음).

## Driving it with fv

Preconditions:

- `$fv doctor` exit 0.
- `ag=$($fv spawn lead)`.

- **서버 재시작.** `$fv runner $ag -step-wait 2s`, `t=$($fv ask $ag survive | jq -r .id)`, `$fv stream-until $t tool_start`. 시각 `B=$(date +%s)` 를 적고 `$fv server-restart KILL 3` (stderr `up again on <같은 두 주소>`): 서버는 `B+3` 보다 늦게 다시 뜬다. `$fv stream $t` 가 한 턴 전체: `turn_input turn_state(queued) turn_state(running) context step_start tool_start tool_end step_end step_start step_end turn_end turn_state(done/completed)` (바로 이어 반복된 queued 만 하나로 셈, E6 의 `settled`), 어댑터 seq `1`–`8`. 캡처(`evidence/streams/$t.N.sse`)의 `at` 으로 둘째 `step_start` 와 `turn_end`, 그리고 `$fv turn $t | jq -r .state.ended_at` 이 `B+3` 보다 앞(시각이 러너 것), 첫 `step_end` 에서 둘째 `step_start` 까지 1.5–3초, `started_at` 에서 `ended_at` 까지 3–6초. `$fv doctor` exit 0, 기기 `verify` 토큰이 계속 통한다.
- **러너 재시작.** (서버가 떠 있는 run 에서) `$fv runner $ag -step-wait 2s`, `t=$($fv ask $ag first | jq -r .id)`, `$fv stream-until $t tool_start`, `$fv runner-kill $ag`, `$fv runner-again $ag` 가 `running`. `$fv wait $t` 가 `"outcome":"failed"` 와 `runner restarted`. `$fv stream $t | grep -c turn_end` 가 `1`. `t2=$($fv ask $ag second | jq -r .id)`, `$fv wait $t2` 의 `final_text` 에 `first` 와 `second`.
- **다른 스풀.** `$fv runner $ag`, `t=$($fv ask $ag hi | jq -r .id)`, `$fv wait $t`, `n=$($fv stream $t | wc -l)`, `$fv runner-kill $ag`, `$fv runner-again $ag --spool "$FV_DIR/pods/$ag/other-spool"` 가 `exited 4`. `$fv log runner-$ag` 끝에 `the spool is not the one this pod run has been writing`. `$fv stream $t | wc -l` 이 `n` 과 같다.
- **새 pod run.** 옛 run `pr1=$(sed -n 's/^FACTORY_POD_RUN=//p' "$FV_DIR/pods/$ag/env")`. `$fv follow pods pod_stopped` 를 연 뒤 `$fv runner $ag` 를 다시 하면 새 `pr_…` 가 나오고, 몇 초 안에 `evidence/streams/follow-pods.current` 에 `pod_run` 이 `$pr1`, `reason` 이 `replaced` 인 `pod_stopped` 하나(운영자 명령이 DB 에 쓴 것을 서버가 1초마다 읽는다). 다음 `ask` 가 completed.
- **SIGTERM (마지막에).** 서버를 멈추니 이 run 의 마지막 여정이다. `$fv follow open turn_state`, `$fv server-stop TERM` 이 `stopped in 0s`…`5s`. `$fv follow-show open` 이 `(closed: …)`. 더 돌 것이 있으면 `$fv down` 후 `up` 으로 새 run(새 DB 라 에이전트도 새로 만든다).
- **증거.** transcript 의 stop·start 줄과 시각, `logs/factoryd.log` (두 번의 `api on`), `logs/runner-$ag.log`, 스트림 캡처.

## Gotchas

- `server-restart` 는 같은 포트로 다시 연다. 내려 둔 사이 다른 프로세스가 그 포트를 잡으면 `bind: address already in use` 로 실패한다. 그건 손 재현의 한계다: e2e(E6)는 소켓을 쥔 채 넘겨서 이 경쟁이 없다. 실패하면 `fv log` 를 보고 새 run 으로 다시.
- 내려 둔 시간이 길면(러너의 연결 기한을 넘기면) 다른 경로가 된다. 기본 3초는 E6 과 같다.
- `server-stop` 뒤에는 서버가 없다. `doctor` 가 `factoryd: DOWN` 을 말한다. `server-restart` 는 떠 있는 서버를 전제로 하지 않지만, 같은 포트가 비어 있어야 한다.
- `runner-again --spool` 은 그 pod 의 설정 파일을 바꾼다. 원래 스풀로 돌아가려면 `fv runner` 로 새 pod run.
- Follow curl 이 SIGTERM 에 exit 18 로 끝나는 건 정상이다(서버가 스트림을 끊음).
