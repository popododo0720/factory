# 에이전트 바꾸기

사람이 에이전트의 모델과 지시문을 바꾼다 (`PATCH /api/v1/agents/{id}`). 바꾸기는 커밋 하나다: 에이전트 행과 `agent_changed` 기록. 턴은 건드리지 않는다. 모델과 지시문은 제어 루프가 한 바퀴마다 도는 턴과 함께 한 번 읽고, 그 바퀴의 `turn` 메시지가 읽은 값을 싣는다. 경계는 그 읽기다. 커밋 뒤에 읽은 바퀴부터 새 값이고(커밋 때 대기 중이던 턴은 새 값), 커밋 전에 읽은 바퀴는 커밋 뒤에도 옛 값의 `turn` 을 보낼 수 있다. 다음 바퀴가 같은 턴을 새 값으로 다시 보내는데, 이미 받은 러너는 그걸 버려서 턴은 옛 값으로 끝까지 가고, 게이트웨이 대기 칸에 아직 남은 메시지(쓰기 루프가 안 가져간 것)면 새 것으로 바뀔 수 있어서 턴이 새 값으로 시작한다. 쓰기 루프가 이미 가져간 메시지는 옛 값으로 도착한다. 턴이 실제로 무엇으로 돌았는지는 그 턴의 어댑터 `context` 기록이 말한다. 같은 값을 다시 보내면 200 이고 아무것도 안 쓴다.

## Sub-features

- `change-model`: `{"model":"m2"}` 는 200 과 바뀐 에이전트, `GET` 도 새 값. `agent_changed` 하나, 에이전트는 그 에이전트, 턴 없음, payload 에 바뀐 필드만 `from`·`to` 전문과 `by` (기기). 지시문은 `""` 로도 바뀐다.
- `change-same`: 같은 값을 다시 보내면 200 과 같은 에이전트, `agent_changed` 는 안 늘어난다.
- `change-next-turn`: 끝난 턴 뒤에 모델과 지시문을 바꾸면 다음 턴의 `context` 가 새 모델과 새 지시문이고, pod run 과 러너 프로세스는 그대로다 (E15).
- `change-while-running`: 턴이 도는 중에 바꾸면 그 턴은 옛 모델로 `completed`, `context` 하나, `turn_end` 하나. 러너는 안 죽고 다음 턴은 새 모델이다 (E17).
- `change-context`: 그 대화의 앞 `context` 와 다른 `context` 바로 다음 id 에 `context_change` 하나 (출처 `derived`, 같은 턴, 같은 시각). payload 는 바뀐 것만: `system_prompt_changed`, 모델의 `model_from`·`model_to`, 도구의 `tools_added`·`tools_removed`(이름 정렬). 그리고 비교한 두 `context` 기록의 id: `context_from`(그 대화의 바로 앞 `context`, 같은 턴의 것일 수 있다), `context_to`(이것이 따라붙은 `context`). 이 필드 전에 쓰인 기록에는 없다. 대화의 첫 `context` 와 앞과 같은 `context` 에는 없다. 새 대화(`--new`)의 첫 턴에도 없다 (E16).
- `change-refusals`: 바꿀 수 없는 필드(`name`)는 그 이름을 댄 400, 빈 객체·빈 모델·`null` 은 400, 파드 토큰은 본문과 상관없이 403, 없는 에이전트는 404.

## How to get to it (user POV)

- `PATCH /api/v1/agents/{id}` (기기 토큰), 본문 `{"model":"…","instructions":"…"}` 중 하나 이상. 답은 `Agent`.
- 기록은 `GET /api/v1/follow?types=agent_changed,context_change`. `context_change` 는 그 턴의 스트림에도 나온다.

## Driving it with fv

Preconditions:

- `$fv doctor` exit 0.
- `ag=$($fv spawn changer)` (모델 `m1`, 지시문 `be brief`).

- **모델 바꾸기.** `$fv follow ch agent_changed` 를 먼저 연다. `$fv call PATCH /api/v1/agents/$ag '{"model":"m2"}' | jq -r .model` 이 `HTTP 200` 과 `m2`, `$fv call GET /api/v1/agents/$ag | jq -r .model` 도 `m2`.
- **기록.** `$fv follow-show ch` 에 `agent_changed server` 한 줄. payload 는 `sed -n 's/^data: //p' "$FV_DIR/evidence/streams/follow-ch.current" | jq -c .payload` 가 `{"by":{"type":"user","device":"dv_…"},"model":{"from":"m1","to":"m2"}}`: `instructions` 키가 없다.
- **같은 값.** 같은 PATCH 를 다시 하면 `HTTP 200`, `$fv follow-show ch` 의 `agent_changed` 는 여전히 한 줄.
- **다음 턴.** `$fv runner $ag`, `t1=$($fv ask $ag one | jq -r .id)`, `$fv wait $t1`. `$fv record $t1 context | jq -r '.payload.model + " " + .pod_run'` 가 `m2 pr_…`. `$fv call PATCH /api/v1/agents/$ag '{"model":"m3","instructions":"be long"}'`. `t2=$($fv ask $ag two | jq -r .id)`, `$fv wait $t2` 가 `completed`, `$fv record $t2 context` 의 `.payload.model` 이 `m3`, `.payload.system_prompt` 에 `be long` 이 있고 `be brief` 는 없으며, `.pod_run` 이 첫 턴과 같다. `$FV_DIR/pids/runner-$ag` 의 pid 가 PATCH 전과 같다.
- **파생 기록.** `$fv record $t1 context_change` 는 빈 출력 (대화의 첫 `context`). `$fv record $t2 context_change` 가 한 줄: `.payload` 에서 두 id 를 뺀 것이 `{"system_prompt_changed":true,"model_from":"m2","model_to":"m3"}`, `.payload.context_from` 이 `$t1` 의 `context` id, `.payload.context_to` 가 `$t2` 의 `context` id, `.source` 가 `derived`, `.turn` 이 `$t2`, `.at` 이 `$t2` 의 `context` 와 같고, `.id` 가 그 `context` 의 id + 1. 두 id 각각 `$fv call GET "/api/v1/records?after=<id-1>&limit=1"` 의 `.records[0]` 이 그 id, 종류 `context`.
- **도는 중.** `$fv runner $ag -step-wait 5s` (새 pod run), `t3=$($fv ask $ag three | jq -r .id)`, `$fv stream-until $t3 step_start`, `$fv call PATCH /api/v1/agents/$ag '{"model":"m4"}'`. `$fv wait $t3` 가 `completed`, `$fv record $t3 context` 가 한 줄이고 모델 `m3`, `$fv stream $t3` 에 `turn_end` 한 줄. `t4=$($fv ask $ag four | jq -r .id)` 의 `context` 모델이 `m4` 이고 `completed`. `$fv log runner-$ag` 에 `server bug` 가 없다. `$fv record $t3 context_change` 는 빈 출력 (`$t2` 와 같은 `context`), `$fv record $t4 context_change` 의 payload 는 두 id 를 빼면 `{"system_prompt_changed":false,"model_from":"m3","model_to":"m4"}` 이고, `context_from` 은 `$t3` 의 `context` id (바뀐 적 없어도 바로 앞 것).
- **거절.** `$fv call PATCH /api/v1/agents/$ag '{"name":"x"}'` 가 `HTTP 400` 이고 message 가 `name:` 으로 시작. `'{}'`, `'{"model":""}'`, `'{"model":null}'` 도 `HTTP 400`. `$fv --as pod:$ag call PATCH /api/v1/agents/$ag '{"model":"m9"}'` 가 `HTTP 403`, `$fv call PATCH /api/v1/agents/ag_nope '{"model":"m9"}'` 가 `HTTP 404`. 그 뒤 `GET` 의 모델은 그대로 `m4`.
- **증거.** transcript 의 PATCH 줄, `evidence/streams/follow-ch.*.sse`, `evidence/streams/$t3.*.sse`.

## Gotchas

- 지워진 에이전트의 409 `agent_deleted` 는 사람의 길이 없다(삭제 API 가 아직 없음). 원본은 `TestUpdateAgentRefusals`, `TestUpdateAgentOverHTTP` (`go test ./internal/api`) 와 `TestUpdateAgentSeesADeletedAgent` (`go test ./internal/store`): SQL 로 `deleted_at` 을 넣는다.
- 도는 턴에 바꾸면 루프가 같은 턴의 `turn` 을 새 모델로 한 번 더 보내고 러너가 R1 로 버린다. 그 두 번째 `turn` 은 서버와 러너 사이 연결에서만 보인다: fv 로는 못 보고 E17 이 중계(tap)로 센다. fv 로 보는 것은 그 결과(턴 하나가 옛 모델로 끝까지, 러너 생존)다.
- 루프가 값을 읽은 뒤 `turn` 을 보내기 전에 PATCH 가 커밋되면, 그 첫 `turn` 은 옛 값이다. 사람 손으로 그 틈을 맞출 수 없어서 원본은 `TestChangeBetweenReadAndTell` (`go test ./internal/control`) 이다.
- 같은 값의 PATCH 가 커밋도 안 하는 것(그래서 아무것도 안 깨움)은 `TestUpdateAgentToTheSameValues`, `TestUpdateAgentWithoutAChange` 가 원본이다. fv 로는 기록 수가 그대로인 것만 본다.
- 기록 쓰기가 실패하면 행도 안 바뀌는 것(한 트랜잭션)은 `TestUpdateAgentIsOneTransaction` (`go test ./internal/store`).
- `context_change` 는 같은 대화의 앞 `context` 와 비교한다. `--new` 로 연 대화의 첫 턴에는 설정을 바꿨어도 없다. 마이그레이션 7 전부터 있던 대화도 다음 `context` 가 첫 스냅샷으로 취급돼 한 번 빠진다.
- 재전송된 `context` 가 `context_change` 를 또 만들지 않는 것, `context` 뒤에 다른 턴의 기록이 와서 run 이 끝나도 앞의 `context_change` 는 남는 것은 `TestContextChange`, `TestContextChangeBeforeAMismatch` (`go test ./internal/store`) 가 원본이다.
- `-step-wait` 가 짧으면 PATCH 전에 턴이 끝나서 "도는 중" 이 아니게 된다.
