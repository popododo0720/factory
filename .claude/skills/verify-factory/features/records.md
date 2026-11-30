# 기록 읽기 (끝 있는)

`GET /api/v1/records` 는 기록을 오래된 것부터 한 쪽씩 읽고, `end` 로 끝을 알려 준다. `Follow` 와 달리 끝이 있다. 에이전트(`agent`), 그 아래 전부(`subtree=true`), 종류(`types`)로 거른다. 거르는 읽기는 색인이 없어서 한 번에 id 4096개 구간만 보므로, 빈 쪽이어도 `end` 가 false 면 `next` 로 이어 읽는다.

## Sub-features

- `records-all`: `after=next` 로 `end` 까지 읽은 id 들이 1부터 마지막까지 빠짐·겹침 없이 한 번씩 (E18: 같은 구간의 `Follow`(`Last-Event-ID: 0`)와 같은 기록).
- `records-agent`: `agent=` 는 그 에이전트의 기록만. 에이전트 없는 기록(`device_paired`)과 남의 기록은 없다. `subtree=true` 는 자식 것도.
- `records-types`: `types=a,b` 는 그 종류만.
- `records-empty-page`: 아무것도 안 맞는 필터에 기록 4096개 초과: 빈 쪽, `next` 4096, `end` false. 이어 읽으면 `end` true.
- `records-refusals`: 파드 토큰 403, 없는 에이전트 404, `limit` 1~500 밖·`subtree` 만·같은 매개변수 두 번은 400.
- `records-before`: `before=N` 은 id 가 N 보다 작은 기록을 최신부터 (`0` 은 가장 최신부터). `before=next` 로 `end` 까지 읽은 id 들 = `after` 로 읽은 것을 뒤집은 것 (거르기마다). `next` 는 늘 1 이상, `end` 는 `next` 가 1 일 때. `after` 와 같이 오면 400. 아래에 아무것도 없으면 `{"records":[],"next":1,"end":true}`. 빈 쪽은 같은 4096 구간 (E1b).

## How to get to it (user POV)

- `GET /api/v1/records?agent=ag_…&subtree=true&types=a,b&after=N&limit=N` (기기 토큰). 답은 `{"records":[…],"next":N,"end":bool}`.
- 최신부터: `after` 대신 `before=0`, 다음은 `before=.next`.

## Driving it with fv

Preconditions:

- `$fv doctor` exit 0.
- `lead=$($fv spawn lead)`, `$fv spawn other`, `kid=$($fv call POST /api/v1/agents "{\"parent\":\"$lead\",\"name\":\"kid\",\"lifetime\":{\"type\":\"standing\",\"pod\":\"on_demand\"}}" | jq -r .id)`, `$fv runner $lead`, `$fv runner $kid`, 턴 셋(`lead`, `kid`, `lead`)을 `$fv wait` 까지.

- **끝까지.** `after=0` 에서 `$fv call GET "/api/v1/records?limit=10&after=$after"` 를 `.end` 가 true 일 때까지 `after=.next` 로. 모은 id 수 = 마지막 id, `sort -n | uniq` 해도 같은 수.
- **에이전트.** `?agent=$lead&limit=500` 의 `[.records[].agent]|unique` 가 `$lead` 하나. `&subtree=true` 면 `$lead`·`$kid` 둘이고 수는 전체에서 `device_paired` 와 `other` 의 `agent_created` 를 뺀 것.
- **종류.** `?types=turn_end,device_paired` 가 `device_paired`(agent 없음) 하나와 턴마다 `turn_end` 하나.
- **빈 쪽.** fv 의 DB(`$FV_DIR/data/factory.db`)에 다른 연결로 기록 4500개를 넣는다 (Python `sqlite3`: `INSERT INTO events (agent, turn, source, at, type, payload) VALUES ('', '', 'server', 1, 'noise', x'7b7d')`). `?types=nope` 이 `{"records":[],"next":4096,"end":false}`, 이어서 `&after=4096` 이 `end: true`. `?agent=$lead&limit=500` 은 두 쪽: 앞 기록들과 `end` false, 그 뒤 새 턴의 기록과 `end` true.
- **거절.** `$fv --as pod:$lead call GET /api/v1/records` 가 `HTTP 403`, `?agent=ag_nope` 이 `HTTP 404`, `?limit=501`·`?subtree=true` 가 `HTTP 400`.
- **최신부터.** `before=0` 에서 `?limit=10&before=$before` 를 `.end` 까지 `before=.next` 로: id 들이 **끝까지** 의 것을 `sort -rn` 한 것과 같다. `?agent=$lead&subtree=true&limit=3` 도 그 500개 한 쪽의 id 를 뒤집은 것. `?before=5&after=1` 은 `HTTP 400`, `?before=1` 은 `{"records":[],"next":1,"end":true}`. 기록 4500개를 넣은 뒤 `?types=nope&before=0` 은 빈 쪽, `next` = 가장 최신 id(`?before=0&limit=1`) − 4095, `end` false, 이어서 `before=.next` 가 `{"records":[],"next":1,"end":true}`.
- **증거.** transcript 의 `GET /api/v1/records` 줄.

## Gotchas

- 빈 쪽은 끝이 아니다. `end` 만 본다.
- `end` 는 그 읽기가 시작될 때 있던 기록까지다. `after` 로 읽을 때, 그 뒤에 온 것은 `next` 부터 다시 읽으면 나온다 (`TestRecordsCommittedWhileReading`, `go test ./internal/api`). `before` 로 내려 읽을 때는 `next` 를 이어 써도 새 기록이 안 나온다: Follow 나 새 `before=0` 읽기로 읽는다.
- `before` 를 모르는 옛 서버는 그것을 무시하고 오래된 것부터 준다 (id 1, `next` 1, `end` false 를 되풀이). 내려 읽는 쪽은 쪽마다 id 가 줄고, `next` 가 1 이상이고, `end` 가 `next` 1 과 맞는지 보고 어긋나면 멈춘다.
- 읽는 중에 아래에 새로 생긴 에이전트의 기록은 그 읽기에 안 나오고, `after` 로는 `next` 부터 다시 읽으면 나온다. 페이지는 에이전트 목록을 읽은 순간의 최신 id 까지만 본다 (`TestRecordsChildMadeWhileReading`, `TestAgentSet`). 사람 손으로 그 틈을 맞출 수 없다.
- 지워진 에이전트의 하위 트리는 아직 길이 없다 (삭제 API 가 없음).
