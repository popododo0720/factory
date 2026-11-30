# 메시지와 턴 스트림

기기가 에이전트에게 메시지를 보내면 턴이 생기고, 파드의 러너가 어댑터로 돌린다. 턴 스트림은 그 턴의 기록을 생기는 대로 보내고 턴이 끝나면 닫힌다. 같은 세션의 다음 메시지는 대화를 잇는다. 어댑터가 쓴 파일(blob)은 러너가 서버로 올린다.

## Sub-features

- `turns-send`: `POST /api/v1/agents/{id}/turns` 가 201 과 queued 턴을 준다 (E1).
- `turns-stream`: 스트림이 `turn_input`, `turn_state` queued·running, 어댑터 기록(`context` … `turn_end`), `turn_state` done 순으로 오고, done 뒤 서버가 닫는다. `turn_end` 바로 다음 id 가 done. 기록은 끝에 몰리지 않고 생기는 대로: 첫 `step_end` 를 받은 때 턴이 아직 running (E1).
- `turns-session`: 같은 세션의 두 번째 턴은 앞 턴이 끝난 뒤 돌고 앞 입력을 본다. `--new` 는 새 세션 (E2).
- `turns-key`: 같은 key 두 번은 같은 턴(201 다음 200), 다른 입력에 같은 key 는 409 `key_reused` (E4).
- `turns-resume`: `Last-Event-ID` 로 다시 열면 그 뒤 기록부터, 빠짐도 반복도 없이 (E5).
- `turns-blob`: 어댑터가 쓴 파일이 `tool_end` 의 `result.saved.blob` (sha256) 으로 저장되고, 서버 blob 디렉터리에 그 해시의 파일이 있다 (e2e 없음).

## How to get to it (user POV)

- `POST /api/v1/agents/{id}/turns` `{"input":…, "key":…, "session":{"type":"new"}}`.
- `GET /api/v1/turns/{id}` (상태), `GET /api/v1/turns/{id}/stream` (SSE, `Last-Event-ID`).
- 운영자: `factoryd pod-run` 으로 파드를 띄워야 턴이 돈다 (단계 2).

## Driving it with fv

Preconditions:

- `$fv doctor` exit 0.
- `ag=$($fv spawn lead)` 로 새 에이전트.

- **파드.** `$fv runner $ag -step-wait 2s`. `pr_…` 가 나오고 `$fv doctor` 에 `runner-$ag: running`.
- **보내기.** `t=$($fv ask $ag "code word is plum" --key k1 | jq -r .id)`. stderr `HTTP 201`, transcript 의 답에 `"state":{"type":"queued"`.
- **스트림.** `$fv stream $t`. 기록이 `turn_input`, `turn_state … queued`, `turn_state … running`, `context`, `step_start`, `tool_start`, `tool_end`, `step_end`, `step_start`, `step_end`, `turn_end`, `turn_state … done/completed` 순이고(바로 이어 반복된 queued 하나는 같은 것으로 셈: 파드가 뜨는 동안 다시 기다린 것), 어댑터 기록의 seq 가 1 부터 하나씩 는다. exit 0 (서버가 닫음). 생기는 대로 오는지는: 다른 셸에서 `$fv stream-until $t step_end` 가 exit 0 으로 끝난 바로 뒤 `$fv turn $t | jq -r .state.type` 이 아직 `running` 이다(둘째 스텝이 2초). 첫 `step_end` 가 턴이 도는 동안 왔다는 뜻이다.
- **결과.** `$fv wait $t` 가 `"outcome":"completed","final_text":"Seen in this session: code word is plum"`.
- **같은 key.** `$fv ask $ag "code word is plum" --key k1` 은 `HTTP 200` 이고 id 가 `$t`. `$fv ask $ag "other" --key k1` 은 `HTTP 409` 와 `key_reused`.
- **대화 잇기.** `t2=$($fv ask $ag "what was it?" | jq -r .id)`, `$fv wait $t2` 의 `final_text` 에 `code word is plum | what was it?`. `t3=$($fv ask $ag "anything?" --new | jq -r .id)`, `$fv wait $t3` 가 completed 이고 그 `final_text` 에 `plum` 이 없고 `$fv turn $t3 | jq -r .session` 이 `$t` 의 세션과 다르다.
- **이어 읽기.** `all=$($fv stream $t | cut -d' ' -f1)` (전체 id), `mid=$(sed -n 4p <<<"$all")`, `rest=$($fv stream $t $mid | cut -d' ' -f1)`. `rest` 의 첫 id 가 `mid` 다음 기록이고, `all` 의 처음 네 id(`head -n 4`) 뒤에 `rest` 를 붙이면 `all` 과 줄 하나하나 같다. 두 출력을 통째로 합치면 앞 넷 뒤의 기록이 두 번 들어가니 그렇게 비교하지 않는다.
- **blob.** `$fv blob $t` 가 `<sha256>: held, 17 bytes, hash ok` (입력 글자 수만큼).
- **증거.** `evidence/streams/$t.*.sse`, transcript 의 보내기·wait 줄.

## Gotchas

- 러너 없이 보내면 턴은 queued (`reason` `pod_starting` 일 수 있음) 로 남는다. 실패가 아니다: `fv runner` 를 띄우면 돈다.
- `settled`: 러너가 붙는 동안 queued `turn_state` 가 두 번 올 수 있다(두 번째는 `pod_starting`). 순서 단정에서 연달은 queued 는 하나로 본다.
- 가짜 어댑터의 답은 "그 세션이 본 입력 전부" 다. 중단된 턴의 입력도 들어간다.
- `stream` 은 서버가 닫을 때까지 기다린다(`FV_STREAM_MAX`, 기본 60초). 도는 턴 중간을 보려면 `stream-until`.
- blob 은 API 로 읽는 길이 아직 없다. `fv blob` 은 서버 디스크(`$FV_DIR/data/blobs/<두 글자>/<sha256>`)를 본다: 운영자가 보는 부수 효과다.
