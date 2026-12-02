# 페어링과 기기

운영자가 서버 쪽에서 한 번 쓰는 코드를 받고, 기기가 그 코드로 토큰을 받는다. 해지된 기기는 바로 끊기고 다시 못 쓴다. 파드 토큰으로는 사람 일을 못 하고, 기기 토큰으로는 러너 포트에 못 붙는다.

## Sub-features

- `pair-code`: `factoryd pair` 가 코드를 주고, 그 코드로 `POST /api/v1/pair` 가 기기와 토큰을 준다 (E9).
- `pair-once`: 같은 코드를 두 번째 쓰면 거절 (E9).
- `device-revoke`: 해지하면 그 기기의 스트림이 바로 닫히고 그 토큰은 401, 다른 기기는 `device_revoked` 를 본다 (E7).
- `pod-token`: 파드 토큰은 사람 호출에 403, 기기 토큰은 러너 포트에 401 (E8).

## How to get to it (user POV)

- 운영자: 서버 파드 안에서 `factoryd pair --db PATH` (`fv code`, `fv pair` 가 이걸 부른다).
- 기기: `POST /api/v1/pair` `{"code":…,"name":…}`, 그 뒤 `Authorization: Bearer <token>`.
- 기기: `GET /api/v1/devices`, `DELETE /api/v1/devices/{id}`.
- 파드: `factoryd pod-run` 이 준 `FACTORY_TOKEN`.

## Driving it with fv

Preconditions:

- `$fv doctor` exit 0.
- 기기 `phone` 이 아직 없다.

- **페어링.** `$fv pair phone`. 기기 id `dv_…` 가 나오고 transcript 에 `POST /api/v1/pair … -> 201`. `$fv --as phone call GET /api/v1/devices` 가 200 이고 `verify`·`phone` 둘 다 있다.
- **코드는 한 번.** `code=$($fv code)`, `printf '{"code":"%s","name":"one"}' "$code" | $fv --as none call POST /api/v1/pair -` 은 201, 같은 코드로 `"name":"two"` 는 400 `pairing_code_invalid`. 코드는 stdin 으로만 넘긴다(`printf` 는 셸 안에서 돌아 `ps` 에 안 보인다). 명령행 본문에 코드를 넣으면 `fv` 가 거절한다.
- **해지.** `$fv --as phone follow ph device_revoked` 와 `$fv follow v device_revoked` 를 연 뒤 `$fv revoke phone` (204). 1초 안에 `$fv follow-show ph` 는 `(closed: curl exit 0)`, `$fv follow-show v` 는 `device_revoked` 한 줄과 `(open)`. `$fv --as phone call GET /api/v1/agents` 는 401.
- **파드 토큰.** `ag=$($fv spawn lead)`, `$fv runner $ag`. `$fv --as pod:$ag call GET /api/v1/devices`, `… POST /api/v1/pairings '{}'`, `… POST /api/v1/agents/$ag/turns '{"input":"hi"}'`, `… GET /api/v1/follow` 이 모두 403.
- **기기 토큰은 러너 포트에 못 붙음.** `$fv --runner-port call GET /` 이 401.
- **증거.** transcript 의 해당 줄들(페어링 본문은 안 쓰고 `(pairing body not written)` 과 상태 코드만, 다른 본문의 토큰은 `(redacted)`), `evidence/streams/follow-ph.*.sse`, `follow-v.*.sse`.

## Gotchas

- `--as none` 은 토큰 없이 부른다. 페어링 호출에만 쓴다.
- Follow 는 지금부터다. 해지 전에 열고, `follow` 가 0.3초 기다린 뒤에 해지한다.
- 해지된 기기 이름으로 다시 `fv pair` 하면 새 기기가 생긴다(토큰 파일을 덮어씀). 옛 기기 id 는 `devices/NAME.id` 에서도 사라진다.
- 코드는 10분 뒤 만료된다. 오래 둔 코드의 400 은 이 기능의 실패가 아니다.
