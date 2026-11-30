# 어댑터 규격

하네스 작성자는 `factory adapter-test` 로 자기 어댑터가 규격(`proto/adapter/SPEC.md`)에 맞는지 본다. 파드에서 규격을 깬 어댑터는 그 턴이 규칙 id 와 함께 failed 로 끝나고, 깬 줄은 저장되지 않고, pod run 은 다음 턴을 받는다.

## Sub-features

- `adapter-test`: 규격에 맞는 어댑터는 `PASS … conforms to adapter protocol 1` 과 exit 0, 깬 어댑터는 `FAIL <rule> …` 줄들과 exit 1 (`go test ./proto/adapter`, `./cmd/factory`).
- `adapter-bad-line`: JSON 이 아닌 줄을 낸 어댑터의 턴은 failed, 오류에 `line.json`, 어댑터 기록은 러너가 쓴 `turn_end` 하나뿐, 다음 턴도 done (E13).

## How to get to it (user POV)

- 하네스 작성자: `factory adapter-test [flags] -- <adapter command> [args]`.
- 사람: 규격을 깬 어댑터가 도는 파드에 메시지를 보냄.

## Driving it with fv

Preconditions:

- `$fv doctor` exit 0.

- **맞는 어댑터.** `$fv adapter-test` 의 마지막 줄이 `PASS …/fakeadapter conforms to adapter protocol 1`, exit 0.
- **깬 어댑터.** `$fv adapter-test -- -break bad-json` 이 `FAIL` 줄들과 `N violation(s): …`, exit 1. 다른 규칙은 `-break` 의 다른 값(`proto/adapter/fakeadapter/main.go` 의 `breakMode`).
- **파드에서 깬 줄.** `ag=$($fv spawn bad)`, `$fv runner $ag -break bad-json`, `t=$($fv ask $ag hi | jq -r .id)`, `$fv wait $t` 가 `"outcome":"failed"` 와 `adapter broke line.json`. `$fv stream $t | grep adapter` 가 `turn_end` 한 줄.
- **pod run 은 삶.** `t2=$($fv ask $ag again | jq -r .id)`, `$fv wait $t2` 가 `"type":"done"`. `$fv doctor` 에 `runner-$ag: running`.
- **증거.** transcript 의 adapter-test 줄(exit 와 마지막 줄), `evidence/streams/$t.*.sse`, `logs/runner-$ag.log`.

## Gotchas

- `-break` 는 가짜 어댑터의 시험용 플래그다. 진짜 하네스에는 없다. 진짜 pi 어댑터의 규격 확인은 `harness/pi` 의 `test/offline.sh` (Node 필요, CI 의 `harness-pi` job) 이고 이 스킬 범위 밖이다.
- `adapter-test` 는 어댑터를 여러 번 띄운다. 수 초 걸린다.
- 깬 어댑터 뒤 다음 턴의 outcome 은 그 모드에 따라 다르다(`bad-json` 은 매 턴 깨짐). 단정은 "done 이 됨" 까지만.
