# 단계 2 줄을 CLI 로

설계 §10 단계 2 의 확인 항목을 사람이 쓰는 `factory` 바이너리로 한 번씩, 한 여정에서 순서대로 돈다 (Shared `2026-11-30-agent-update-cli` rationale §9 E6). 운영자가 하는 일(코드 받기, 파드 띄우기, 서버 죽였다 살리기)만 `fv` 로 하고, 사람이 하는 일은 모두 `$fv cli NAME …` (= `factory`) 다. 각 항목의 자세한 경우는 다른 feature 가 원본이고, 여기는 그것들이 한 사람의 하루처럼 이어져도 참인지 본다.

## Sub-features

- `stage2-connect`: `factory connect` (운영자 코드), 그 기기에서 `factory device pair` 로 둘째 기기를 `factory connect`.
- `stage2-revoke`: 둘째 기기가 `factory ask` 로 턴을 따라가는 중에 첫 기기가 `factory device revoke` 하면, 둘째 기기의 `ask` 가 답 없이 3 으로 끝나고 (열린 스트림이 닫힘) 그 뒤 `factory log`·`factory ask` 도 3. 첫 기기의 `factory log` 는 같은 턴을 끝까지 0 으로 읽는다.
- `stage2-conversation`: 같은 에이전트에 `ask` 두 번이면 둘째 답이 첫째 입력을 보고 두 턴의 세션이 같다 (대화가 이어짐). `--new` 면 새 세션이고 앞 입력 둘 다 안 본다.
- `stage2-restart-log`: `ask` 가 턴을 따라가는 중에 서버를 죽였다 살리면 `ask` 가 0 과 답. 다시 붙은 `ask` 의 표준 오류와 그 턴의 `factory log` 가 서버의 기록과 한 줄씩 같다: 같은 순서, 같은 기록, 시각 차이 1ms 안. `log` 의 `total` 도 서버 기록대로, `log --json` 의 id 들 = 서버 기록의 id 들. 두 스텝 사이 시간이 러너가 찍은 대로 (약 2초).
- `stage2-model`: 러너를 띄워 둔 채 `factory agent set --model m2` 뒤 턴의 `context` 기록 모델이 정확히 `m2` (그 전은 `m1`), `ask` 의 줄도 그대로.
- `stage2-instructions-audit`: `factory agent set --instructions` 뒤 `ask` 의 턴이 그 지시문으로 돈다 (`context` 기록의 시스템 프롬프트 끝). `factory audit <agent>` 에 `agent_changed` (모델, 지시문) 와 그 턴의 `context_change  system prompt changed`.

## How to get to it (user POV)

자기 PC 의 `factory`: `connect`, `device pair·revoke`, `agent create·set`, `ask`, `log`, `audit`. 운영자: `factoryd pair`, `factoryd pod-run`, factoryd 프로세스 다시 띄우기.

## Driving it with fv

Preconditions: `$fv doctor` exit 0. `api=http://$FV_API` (`. $FV_DIR/state.env`). 운영자 조작을 턴 중간에 할 때는 CLI 를 앞에서 `$fv cli` 로 돌리고, 조작은 fv 명령만으로 된 트리거를 뒤에서 돌린다: 먼저 가장 최신 기록 id `c` (`$fv call GET "/api/v1/records?before=0&limit=1"` 의 `.records[0].id`), 트리거는 `?agent=<id>&types=step_start&after=$c` 를 (`end` 가 false 인 빈 쪽은 `next` 로 이어) 읽어 `step_start` 가 보이면 조작하고 그 exit 코드로 끝난다. 기한은 모두 합쳐 30초(`ON_STEP_MAX`)이고 읽기 하나하나도 남은 시간 안에서 끊는다: 그 안에 없으면 조작 없이 1. 바이너리를 셸이나 fv 가 백그라운드로 돌리지 않는다 (AGENTS.md).

- **연결.** `$fv code | $fv cli desk connect $api --name desk` 가 0 과 `connected to $api as dv_… (desk)`. `code=$($fv cli desk device pair | sed -n 's/^code: *//p')`, `printf '%s\n' "$code" | $fv cli pad connect $api --name pad` 가 0 과 `connected … (pad)`.
- **에이전트와 파드.** `$fv cli desk agent create s2 --harness pi --model m1` 첫 줄이 `ag_… s2`. `$fv runner <그 id> -step-wait 2s` (여정 끝까지 이 러너 하나).
- **끊기.** 트리거 `$fv cli desk device revoke <pad id>` 를 뒤에 두고 `$fv cli pad ask s2 "pad asks"` 가 3, 표준 출력 비어 있음, 표준 오류에 `unauthenticated`. 트리거가 0 과 `revoked <id>`. 그 턴 `t` (표준 오류 첫 줄의 첫 칸) 에 `$fv cli pad log $t` 가 3, `$fv cli pad ask s2 hi` 가 3. `$fv cli desk log $t` 는 0 이고 끝 줄이 `Seen in this session: …pad asks`.
- **대화.** `$fv cli desk ask s2 first` 다음 `$fv cli desk ask s2 second` 의 표준 출력이 정확히 `Seen in this session: pad asks | first | second` (가짜 어댑터가 세션의 입력을 차례로 붙인다), 두 턴(표준 오류 첫 줄의 첫 칸)의 `$fv turn` 의 `session` 이 같다. `$fv cli desk ask s2 third --new` 의 표준 출력이 정확히 `Seen in this session: third` (앞 입력 어느 것도 없음)이고, `session` 이 앞과 다르다.
- **서버 재시작.** 트리거 `$fv server-restart KILL 3` 을 뒤에 두고 `$fv cli desk ask s2 restarted` 가 0, 표준 출력에 `restarted`, 표준 오류에 `again in`. 트리거가 0 (아니면 실패로 적는다). `$fv record $t` (그 턴의 기록 전부) 와 견주어: `ask` 의 표준 오류와 `$fv cli desk log $t` 의 `+` 줄이 기록마다 한 줄, 같은 순서, 같은 기록(`step 2`, `tool c1 end` 처럼), `+초` 가 `+초.밀리초` 꼴(다른 단위가 붙으면 틀린 줄)이고 기록의 `at` 에서 첫 기록까지 1ms 안. `log` 의 `total` = 마지막 `done` 의 시각, `log --json` 의 id 들 = 기록의 id 들. 기록의 `step 1 end` 와 `step 2` 시각 차이가 1.5–3 (가짜 어댑터의 2초, 러너가 찍은 시각).
- **모델.** 그 전 턴의 `$fv record $t context` 의 `payload.model` 이 정확히 `m1`. `$fv cli desk agent set s2 --model m2` 에 `model m2`. 같은 러너로 `$fv cli desk ask s2 "new model"` 의 턴은 정확히 `m2`, 표준 오류의 줄도 기록과 같다 (`context  m2`). 시스템 프롬프트에 아직 `be brief` 가 없다.
- **지시문과 감사.** `$fv cli desk agent set s2 --instructions "be brief"`, `$fv cli desk ask s2 "new rules"` 가 0, 그 턴의 `context` 기록 `payload.system_prompt` 가 `\n\nbe brief` 로 끝난다 (가짜 어댑터는 지시문을 그대로 붙인다). `$fv cli desk audit s2` 에 `agent_changed  model m1 → m2`, `agent_changed  instructions changed (0 → 8 chars)`, 그 턴의 `context_change  system prompt changed`.
- **증거.** transcript 의 `cli desk …`·`cli pad …` 줄, 스트림 캡처, `logs/runner-<id>.log`. 두 기기의 토큰이 `evidence/`·`logs/` 에 없다: `grep -rqF` 가 1 (2 는 못 읽은 파일이 있다는 뜻이라 실패).

## Gotchas

- `server-restart` 는 같은 포트로 다시 연다 (재시작 feature 의 Gotchas). 그 사이 남이 포트를 잡으면 실패한다: 그 검사가 바로 실패로 적히고, 기다리던 `ask` 는 `fv cli` 의 기한(`FV_CLI_MAX`)에 멈추고 124.
- 내려 둔 3초는 설계 문장의 "5분" 이 아니다. 자동 검사(이 여정, e2e E6)는 모두 3초이고, 5분은 러너 설계 `e2e.md` 87·155행대로 L2 때 손으로 한 번 하는 **남은 항목**이다 (10분 기한 안쪽인지까지). 이 여정은 그것을 증명하지 않는다.
- 끊긴 기기의 `ask` 는 스트림이 닫힌 뒤 한 번 다시 붙어 보고 `unauthenticated` 를 받아 3 으로 끝난다: 1초쯤 걸린다.
- 같은 에이전트의 턴은 하나씩 돈다. `ask --no-wait` 뒤 그 턴이 끝나기 전에 다음 `ask` 를 하면 queued 로 기다린다.
