# 단계 2 줄을 CLI 로

설계 §10 단계 2 의 확인 항목을 사람이 쓰는 `factory` 바이너리로 한 번씩, 한 여정에서 순서대로 돈다 (Shared `2026-11-30-agent-update-cli` rationale §9 E6). 운영자가 하는 일(코드 받기, 파드 띄우기, 서버 죽였다 살리기)만 `fv` 로 하고, 사람이 하는 일은 모두 `$fv cli NAME …` (= `factory`) 다. 각 항목의 자세한 경우는 다른 feature 가 원본이고, 여기는 그것들이 한 사람의 하루처럼 이어져도 참인지 본다.

## Sub-features

- `stage2-connect`: `factory connect` (운영자 코드), 그 기기에서 `factory device pair` 로 둘째 기기를 `factory connect`.
- `stage2-revoke`: 둘째 기기가 `factory ask` 로 턴을 따라가는 중에 첫 기기가 `factory device revoke` 하면, 둘째 기기의 `ask` 가 답 없이 3 으로 끝나고 (열린 스트림이 닫힘) 그 뒤 `factory log`·`factory ask` 도 3. 첫 기기의 `factory log` 는 같은 턴을 끝까지 0 으로 읽는다.
- `stage2-conversation`: 같은 에이전트에 `ask` 두 번이면 둘째 답이 첫째 입력을 본다 (대화가 이어짐). `--new` 면 앞 입력을 안 본다.
- `stage2-restart-log`: `ask` 가 턴을 따라가는 중에 서버를 죽였다 살리면 `ask` 가 0 과 답. 그 턴의 `factory log` 는 기록마다 한 줄(빠진 줄·겹친 줄 없음)이고, 두 스텝 사이 시간이 러너가 찍은 대로 (약 2초).
- `stage2-model`: 러너를 띄워 둔 채 `factory agent set --model m2` 뒤 `ask` 의 `context` 줄이 `m2` (그 전은 `m1`).
- `stage2-instructions-audit`: `factory agent set --instructions` 뒤 `ask`, 그리고 `factory audit <agent>` 에 `agent_changed` (모델, 지시문) 와 `context_change  system prompt changed`.

## How to get to it (user POV)

자기 PC 의 `factory`: `connect`, `device pair·revoke`, `agent create·set`, `ask`, `log`, `audit`. 운영자: `factoryd pair`, `factoryd pod-run`, factoryd 프로세스 다시 띄우기.

## Driving it with fv

Preconditions: `$fv doctor` exit 0. `api=http://$FV_API` (`. $FV_DIR/state.env`). 바이너리를 직접 백그라운드로 돌릴 때는 `env -u FACTORY_SERVER_URL -u FACTORY_TOKEN FACTORY_CONFIG=$FV_DIR/cli/NAME.json $FV_DIR/bin/factory …` (`fv cli` 와 같은 연결).

- **연결.** `$fv code | $fv cli desk connect $api --name desk` 가 `connected to $api as dv_… (desk)`. `code=$($fv cli desk device pair | sed -n 's/^code: *//p')`, `printf '%s\n' "$code" | $fv cli pad connect $api --name pad` 가 `connected … (pad)`.
- **에이전트와 파드.** `$fv cli desk agent create s2 --harness pi --model m1` 첫 줄이 `ag_… s2`. `$fv runner <그 id> -step-wait 2s` (여정 끝까지 이 러너 하나).
- **끊기.** `pad` 가 백그라운드로 `factory ask s2 "pad asks"` 를 돌리고 표준 오류에 `step 1` 줄이 나오면, `$fv cli desk device revoke <pad id>` 가 `revoked <id>`. `pad` 의 `ask` 가 exit 3, 표준 출력 비어 있음, 표준 오류에 `unauthenticated`. 그 턴 `t` (표준 오류 첫 줄의 첫 칸) 에 `$fv cli pad log $t` 가 3, `$fv cli pad ask s2 hi` 가 3. `$fv cli desk log $t` 는 0 이고 끝 줄이 `Seen in this session: …pad asks`.
- **대화.** `$fv cli desk ask s2 first` 다음 `$fv cli desk ask s2 second` 의 표준 출력에 `first` 와 `second`. `$fv cli desk ask s2 third --new` 의 표준 출력에 `third` 가 있고 `first` 는 없다.
- **서버 재시작.** `desk` 가 백그라운드로 `factory ask s2 restarted` 를 돌리고 `step 1` 줄이 나오면 `$fv server-restart KILL 3`. `ask` 가 0, 표준 출력에 `restarted`, 표준 오류에 `again in`. 그 턴의 `$fv cli desk log $t` 의 `+` 줄 수 = `$fv stream $t` 의 줄 수, `step 1 end` 줄과 `step 2` 줄의 `+초` 차이가 1.5–3 (가짜 어댑터의 2초, 러너가 찍은 시각).
- **모델.** 그 전 `ask` 의 표준 오류에 `context   m1`. `$fv cli desk agent set s2 --model m2` 에 `model m2`. 같은 러너로 `$fv cli desk ask s2 "new model"` 의 표준 오류에 `context   m2`.
- **지시문과 감사.** `$fv cli desk agent set s2 --instructions "be brief"`, `$fv cli desk ask s2 "new rules"` 가 0. `$fv cli desk audit s2` 에 `agent_changed  model m1 → m2`, `agent_changed  instructions changed (0 → 8 chars)`, `context_change  system prompt changed`.
- **증거.** transcript 의 `cli desk …`·`cli pad …` 줄, 스트림 캡처, `logs/runner-<id>.log`. 두 기기의 토큰이 `evidence/`·`logs/` 에 없다.

## Gotchas

- `server-restart` 는 같은 포트로 다시 연다 (재시작 feature 의 Gotchas). 내려 둔 3초는 설계 문장의 "5분" 이 아니다: 러너가 끊긴 동안 스풀하는 것은 같고, 길게 내려 두는 경우는 e2e E6 과 러너 테스트가 원본이다.
- 끊긴 기기의 `ask` 는 스트림이 닫힌 뒤 한 번 다시 붙어 보고 `unauthenticated` 를 받아 3 으로 끝난다: 1초쯤 걸린다.
- 같은 에이전트의 턴은 하나씩 돈다. 백그라운드 `ask` 가 끝나기 전에 다음 `ask` 를 하면 queued 로 기다린다.
