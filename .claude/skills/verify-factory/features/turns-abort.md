# 턴 중단

사람이 턴을 중단한다. Queued 턴은 바로 aborted 로 끝나고 어댑터에 가지 않는다. Running 턴은 러너가 멈출 때까지 running 이고, 러너가 어댑터를 멈춰 aborted 로 끝낸다: 도는 스텝을 끝까지 기다리지 않는다. 그 뒤 다음 턴은 그대로 돈다.

## Sub-features

- `abort-running`: 도는 턴의 중단은 그 순간 running 을 답하고, 스텝 시간보다 훨씬 빨리 aborted 로 끝나며, 다음 턴이 completed (E10).
- `abort-queued`: 러너가 받기 전에 중단한 턴은 바로 aborted 이고, 러너를 띄워도 어댑터 기록이 없다 (E11 Queued).
- `abort-twice`: 두 번째 중단이나 끝난 턴의 중단은 아무것도 안 바꾸고 그 순간의 턴을 답한다.
- `abort-human-only`: 파드 토큰의 중단은 403.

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
- **받기 전 턴.** 새 에이전트 `ag2=$($fv spawn early)` 에 러너 없이 `t3=$($fv ask $ag2 hi | jq -r .id)`, `$fv abort $t3 | jq -c .state` 가 바로 `done/aborted`. 그 뒤 `$fv runner $ag2`, 2초 뒤 `$fv stream $t3` 에 `source` 가 adapter 인 기록이 없다.
- **증거.** transcript 의 abort·wait 줄과 시각, `evidence/streams/$t.*.sse`.

## Gotchas

- `-step-wait` 가 짧으면(기본 50ms) 중단 전에 턴이 끝나서 completed 가 나온다. 이건 이 기능의 실패가 아니라 여정이 잘못된 것이다.
- `abort` 의 답만으로는 증명이 아니다. Running 턴의 답은 running 이 맞다: 끝은 `wait` 와 스트림으로 본다.
- E11 의 다른 반쪽(러너에게 턴을 알렸는데 러너가 못 받은 Running 턴)은 서버→러너 방향만 막는 중계가 필요해서 `fv` 로는 못 만든다. `go test -run TestE11AbortNeverReceived ./e2e` 가 원본이다. 보고에 그렇게 적는다.
