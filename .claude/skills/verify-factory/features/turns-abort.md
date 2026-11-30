# 턴 중단

사람이 턴을 중단한다. Queued 턴은 바로 aborted 로 끝나고 어댑터에 가지 않는다. Running 턴은 끝날 때까지 running 이고, 중단은 표시(`turn_abort`)와 러너에게 가는 stop 일 뿐이다. 끝 결과는 실제로 턴을 끝낸 것이 정한다: 보통은 러너가 어댑터를 멈춰 aborted 이고 도는 스텝을 끝까지 기다리지 않지만, 그 전에 어댑터가 턴을 끝냈으면 그 결과(completed 등)다 (`proto/api/openapi.yaml` abortTurn). 그 뒤 다음 턴은 그대로 돈다.

## Sub-features

- `abort-running`: 도는 턴의 중단은 그 순간 running 을 답하고, 스텝 시간보다 훨씬 빨리 aborted 로 끝나며, 다음 턴이 completed (E10).
- `abort-queued`: 러너가 받기 전에 중단한 턴은 바로 aborted 이고, 러너를 띄워도 어댑터 기록이 없다 (E11 Queued).
- `abort-twice`: 두 번째 중단이나 끝난 턴의 중단은 아무것도 안 바꾸고 그 순간의 턴을 답한다.
- `abort-human-only`: 파드 토큰의 중단은 403.
- `abort-never-received` (손 재현, 범위는 Gotchas): 러너가 연결은 연 채 아무것도 못 읽을 때 Running 이 된 턴을 중단하고, 같은 pod run 의 러너를 다시 띄우면 aborted, `turn_end` 하나, 어댑터 기록은 그 `turn_end` 뿐 (E11 Running 의 근사).

## How to get to it (user POV)

- `POST /api/v1/turns/{id}/abort` (기기 토큰, 본문 없음).

## Driving it with fv

Preconditions:

- `$fv doctor` exit 0.
- `ag=$($fv spawn lead)`.

- **도는 턴.** `$fv runner $ag -step-wait 5s`, `t=$($fv ask $ag hi | jq -r .id)`, `$fv stream-until $t step_start`. 그다음 `date +%s.%N; $fv abort $t | jq -c .state` 가 `{"type":"running",…}`. `$fv wait $t; date +%s.%N` 이 `"outcome":"aborted"` 이고 두 시각 차이가 4초보다 작다(스텝 하나가 5초).
- **스트림.** `$fv stream $t` 에 `turn_abort` 한 줄, `turn_end` 한 줄, 마지막 `turn_state … done/aborted`.
- **다음 턴.** `t2=$($fv ask $ag again | jq -r .id)`, `$fv wait $t2 20` 이 `completed`.
- **두 번째 중단.** `$fv abort $t | jq -c .state` 가 같은 done/aborted, `$fv stream $t` 의 `turn_abort` 는 여전히 한 줄.
- **파드 토큰.** `$fv --as pod:$ag abort $t2` 가 `HTTP 403`.
- **러너가 못 읽은 턴.** 새 에이전트 `ag3=$($fv spawn deaf)`, `$fv runner $ag3`, 한 턴을 끝내 둔다(`$fv wait "$($fv ask $ag3 warm | jq -r .id)"`). 그다음 `$fv runner-pause $ag3`, `t4=$($fv ask $ag3 "never received" | jq -r .id)`, 1.5초 뒤 `$fv turn $t4 | jq -r .state.type` 이 `running`, `$fv abort $t4 | jq -r .state.type` 도 `running`. `$fv runner-kill $ag3`, `$fv runner-again $ag3`. `$fv wait $t4` 가 `aborted`, `$fv stream $t4` 에 `turn_end` 하나이고 adapter 기록은 그것뿐.
- **받기 전 턴.** 새 에이전트 `ag2=$($fv spawn early)` 에 러너 없이 `t3=$($fv ask $ag2 hi | jq -r .id)`, `$fv abort $t3 | jq -c .state` 가 바로 `done/aborted`. 그 뒤 `$fv runner $ag2`, 2초 뒤 `$fv stream $t3` 가 exit 0(서버가 닫음)이고 마지막 줄이 `done/aborted`, `source` 가 adapter 인 기록이 없다. 스트림이 실패하면 "없다" 는 증명이 아니다.
- **증거.** transcript 의 abort·wait 줄과 시각, `evidence/streams/$t.*.sse`.

## Gotchas

- `-step-wait` 가 짧으면(기본 50ms) 중단 전에 턴이 끝나서 completed 가 나온다. 이건 이 기능의 실패가 아니라 여정이 잘못된 것이다.
- `abort` 의 답만으로는 증명이 아니다. Running 턴의 답은 running 이 맞다: 끝은 `wait` 와 스트림으로 본다.
- `abort-never-received` 는 E11 Running 의 근사다. e2e 는 러너가 살아서 서버만 못 듣게(중계가 서버→러너만 버림) 하고 연결을 끊어 러너가 다시 붙게 한다. 여기서는 러너를 SIGSTOP 하고 죽인 뒤 같은 pod run 으로 다시 띄운다: 러너 프로세스가 바뀐다(스풀은 같음). 자동 증명의 원본은 `go test -run TestE11AbortNeverReceived ./e2e` 이고, 보고에는 이 손 재현의 범위를 그대로 적는다.
- 중단의 기한들은 사람의 길로 기다리기엔 길어서 단위 테스트가 원본이다: 중단을 요청한 지 기한(`AbortGrace`)이 지나도 도는 턴은 연결 여부와 상관없이 그 pod run 과 함께 끝나고 aborted (`TestAbortGrace`), 루프가 running 으로 읽은 뒤 `turn_end` 가 commit 되면 그 끝이 이기고 run 은 산다 (`TestAbortGraceLosesToTurnEnd`), `LostAfter` 동안 연결이 없던 run 은 crashed 로 끝나고 턴은 failed, 다시 붙으면 처음부터 셈 (`TestLostRunEnds`). 모두 `go test ./internal/control`.
