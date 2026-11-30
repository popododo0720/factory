# Follow

Follow 는 사람이 볼 수 있는 모든 기록을 지금부터 흘려 주는 스트림이다. 다른 기기에서 첫 기기의 턴을 보고, 끊겼다가 `Last-Event-ID` 로 이어 보고, 기기 해지 같은 서버 기록도 본다.

## Sub-features

- `follow-turn`: 두 번째 기기의 Follow 가 첫 기기의 턴의 `turn_input` 과 `turn_state` queued·running·done 을 한 번씩 순서대로 본다. 모든 기록이 그 턴의 것이고, 어댑터 기록과 연 시점 전 턴의 기록은 없다 (E3).
- `follow-from-now`: 턴이 끝난 뒤 커서 없이 연 Follow 는 그 턴의 기록을 하나도 안 받는다 (E3).
- `follow-resume`: 끊긴 Follow 를 `Last-Event-ID` 로 다시 열면 빠짐도 반복도 없다 (E5, E6).
- `follow-types`: `?types=a,b` 로 고른 type 만 온다 (E3, E7).

## How to get to it (user POV)

- `GET /api/v1/follow?types=turn_input,turn_state` (SSE, 기기 토큰, `Last-Event-ID`).

## Driving it with fv

Preconditions:

- `$fv doctor` exit 0.
- `$fv pair phone`, `ag=$($fv spawn lead)`, `$fv runner $ag`.
- Follow 를 열기 전의 턴 하나: `$fv wait "$($fv ask $ag "before the follow" | jq -r .id)"` (연 시점 전 기록이 안 오는지 보려고).

- **다른 기기에서 보기.** `$fv --as phone follow ph turn_input,turn_state`. 그 뒤 `t=$($fv ask $ag "hi from laptop" | jq -r .id)`, `$fv wait $t`.
- **본 것.** `$fv follow-show ph` 가 `turn_input`, `turn_state … queued`, `turn_state … running`, `turn_state … done/completed` 네 줄과 `(open)`. 네 줄 모두 `turn=$t` 다(앞 턴의 것이 하나도 없다). `context`·`step_*` 같은 어댑터 기록은 없다. `evidence/streams/follow-ph.1.sse` 의 `turn_input` payload 의 `from.device` 가 `$FV_DIR/devices/verify.id` 다.
- **이어 보기.** 둘째 줄 id 를 `last` 로 두고 `$fv follow-stop ph`, `$fv --as phone follow ph2 turn_input,turn_state $last`, 0.5초 뒤 `$fv follow-show ph2` 가 셋째·넷째 줄과 같은 id 들이고 모두 `turn=$t`. 같은 때 커서 없이 연 `$fv --as phone follow ph3 turn_input,turn_state` 의 `follow-show ph3` 은 `(open)` 한 줄뿐.
- **증거.** `evidence/streams/follow-ph.*.sse`, `follow-ph2.*.sse`.

## Gotchas

- 지금부터다. 보내기 전에 열어야 한다(`follow` 가 연 뒤 0.3초 기다림).
- 같은 이름으로 다시 `follow` 하면 새 캡처 파일을 만들고 `follow-NAME.current` 가 그걸 가리킨다. 옛 파일은 남는다.
- Follow 는 서버가 닫지 않는 한 열려 있다. 여정이 끝나면 `follow-stop`, 아니면 `down` 이 닫는다.
- 해지 알림(`device_revoked`)은 [페어링과 기기](pairing-devices.md) 의 `device-revoke` 에서 본다.
