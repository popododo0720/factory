# 단계 3: 서버가 띄우고 내리는 에이전트 파드

설계는 Shared `factory-arch/factory/2026-12-01-stage3-pods` 의 rationale.md 7절 표다. 그 kind 열을 `stage3 kind` 가, 실제 클러스터 열을 `stage3 cluster` 가 돈다(아직 자리만).

- `stage3 kind`: kind 클러스터에서. 이 checkout 의 `charts/factory` 를 이번 실행의 네임스페이스 둘(`stage3-<id>`, `stage3-<id>-agents`)에 주어진 이미지와 RuntimeClass 로 설치하고(나머지는 `charts/factory/ci/example-values.yaml`; 하네스는 `fake` 와, step 1 뒤에 생기지 않는 파일을 기다리는 `slow`), 항목을 차례로 본 뒤 그 둘을 지운다. 설치는 두 번이다: 첫째는 `maxRunningPods` 3·`maxAlwaysOnPods` 2·`sleepAfterIdle` 10m (자리를 만드는 길이 내리기뿐이게), 항목 1·9·2·3·4·5. 그것을 지운 뒤 둘째는 `sleepAfterIdle` 20s 로 항목 6.
- `stage3 cluster`: 실제 클러스터 열(Kata, 실제 StorageClass). 단위 E 에서 쓴다. 지금은 항목마다 `못함` 과 exit 3, 아무것도 안 부른다.

환경 값은 레포에 없다. `KUBECONFIG`(kind 의 kubeconfig 파일), `STAGE3_SERVER_IMAGE`·`STAGE3_RUNNER_IMAGE`·`STAGE3_HARNESS_IMAGE`(클러스터에 있는 이미지), `STAGE3_RUNTIME_CLASS`(그 클러스터의 RuntimeClass), 선택으로 `STAGE3_FACTORY`(CLI, 없으면 빌드)·`FACTORY_HELM`·`STAGE3_PROBE_IMAGE`(sh 과 nc 가 있는 이미지, 9 의 탐침; 없으면 9 는 `못함`). CI 의 `stage3` 잡이 이 값을 준다.

## Sub-features

- `stage3-guard`: 무엇을 쓰기 전에. `KUBECONFIG` 가 없거나 파일이 아니면 `클러스터 없음`, 값이 없으면 `환경 값 없음: <이름>`, 둘 다 `kubectl` 을 안 부르고 exit 2. 노드 JSON 을 jq 가 파일에서 읽어, 노드가 없거나 하나라도 `providerID` 가 없거나 `kind://` 로 시작하지 않으면 `kind 가 아님` 으로 exit 2, 그때까지 부른 것은 `get nodes` 뿐(셸을 거치면 마지막 빈 줄이 지워져 빠진 `providerID` 가 통과했다, 리뷰 #125 r1). RuntimeClass 가 없으면 exit 2. 맞으면 그 뒤의 모든 호출이 가드가 읽은 kubeconfig 의 복사본으로 간다. 인자가 틀리면 usage 와 exit 2.
- `stage3-owns`: 지우는 것은 이번 실행이 만든 것뿐이다. 네임스페이스 둘을 `kubectl create` 로 만들어(있으면 그 뒤로 아무것도 안 하고 exit 2, 만든 것만 지움) 그 답의 UID 를 적고, 지울 때 그 UID 를 전제 조건으로 준다(`delete --raw` 와 `DeleteOptions.preconditions.uid`: 그 사이 같은 이름으로 다시 생긴 것은 API 서버가 안 지운다, 리뷰 #125 r2). 에이전트 네임스페이스는 helm 소유 표시를 달고 만들어 릴리스가 넘겨받는다. `helm uninstall` 은 안 부른다(이름으로 지운다): 릴리스와 그 객체는 두 네임스페이스 안에 있고, 차트가 그 밖에 만드는 것은 그 네임스페이스뿐이다. helm 이 실패해도 그 규칙대로. 지우기가 거절되면(이미 없음·UID 가 바뀜이 아니면) stderr 에 네임스페이스와 서버의 답, `FAIL cleanup` (리뷰 #125 r3). Follow 의 curl 은 `-q`(`.curlrc` 안 읽음)·`--noproxy '*'`: 호출자의 `verbose`·프록시가 토큰을 찍거나 다른 데로 보내지 않는다.
- `stage3-always-up` (7절 첫 줄): `--pod always` 로 만든 에이전트의 `pod_started` 가 Follow 에 오고, 그 run 의 파드(`run-` 과 run id 의 sha256 앞 32자리, `compute.Name`)가 생기고 Ready 가 되고, 에이전트가 턴 `first` 에 `Seen in this session: first` 로 답한다(가짜 어댑터는 세션의 입력을 다 나열한다). 에이전트의 상태(`idle`)는 아직 API 에 없어서, Ready 인 파드의 러너가 턴을 받는 것을 `idle` 로 본다.
- `stage3-pod-deleted` (7절 둘째 줄): 그 파드를 `kubectl delete pod` 하면 그 run 의 `pod_stopped` reason `pod_gone`, 이어서 같은 에이전트의 새 run 의 `pod_started`, 새 이름의 파드가 Ready 가 되고 같은 대화로 답한다(답에 앞 턴의 입력 `first` 가 있다: 대화는 에이전트의 볼륨에 있다).
- `stage3-full-evicts-idle` (`3-full-evicts-idle`, 7절 셋째 줄): 2 뒤, 자리(3)가 `s3-always` 와 쉬는 on-demand 둘(`s3-od-a`, `s3-od-b`)로 찼을 때 셋째 on-demand 의 턴(`--no-wait`, id 로). 판정(`order_3`, Gotchas 의 구간): c 의 접수부터 a 의 `evicted` 전까지 자리가 내내 셋으로 찼고 a·b 가 쉬었고, 스케줄러가 읽는 시각으로 a 가 더 오래 쉬었고, 퇴거 뒤 다음 파드 기록이 c 의 첫 `pod_started`, c 가 답한다. a 의 파드는 사라진다. a 의 run 은 a 의 턴이 끝났을 때 살아 있는 것이다.
- `stage3-all-busy-waits` (`4-all-busy-waits`, 7절 넷째 줄): 자리가 `s3-always` 와 일하는 `slow` 턴 둘이면 새 always(`s3-always-2`)의 턴은 `turn_state` queued `capacity` 이고 그 파드는 안 뜬다. slow-1 의 턴을 `factory abort` 하면 그 턴이 aborted 로 끝나고 그 파드가 `evicted`, 그 뒤 다음 파드 기록이 `s3-always-2` 의 첫 `pod_started`, 턴은 `completed`. 판정(`order_4`): `capacity` 기록부터 slow-1 의 `evicted` 전까지 자리가 내내 찼고 slow-2 의 턴이 내내 running. always 의 상태 `starting` 은 API 에 없어서 그 턴의 기다림으로 본다.
- `stage3-always-limit` (`5-always-past-limit`, 7절 다섯째 줄): `maxAlwaysOnPods` 2 에서 둘째 `always` 는 만들어지고 셋째는 CLI exit 1 과 `always_on_limit`(서버가 거절), `agent ls --json` 을 끝까지 jq 한 번으로 읽어 이름으로 본다(목록을 못 읽거나, 에이전트 객체가 아닌 줄이 있으면 FAIL, `s3-on-demand` 가 있어야 읽은 것). 대조: 같은 때 `on-demand` 는 만들어진다.

- `stage3-on-demand-sleeps` (`6-on-demand-sleeps-same-folder`, 7절 여섯째 줄, 둘째 설치): on-demand 에이전트에 첫 턴을 id 로 묻는다(`--no-wait`). 그 턴이 접수되기 전에는 그 에이전트의 파드가 없고, 접수 뒤 뜬 첫 run 이 그 턴을 돌린다(turn_end 의 `pod_run`). 볼륨은 그 run 의 파드에서 읽는다. 그 에이전트가 마지막으로 일한 때부터 `sleepAfterIdle`(20초) 이 지난 뒤에야 그 run 의 `pod_stopped` `idle`, 파드가 사라진다. 마지막으로 일한 때는 스케줄러가 읽는 대로(`PodInfo.LastBusy`) run 의 시작(`pod_started` 의 `at`)과 끝난 턴의 `ended_at` 가운데 늦은 것이고, `pod_stopped` 의 `at` 과 나노초까지 견준다. done 기록의 자리나 `at` 은 쓰지 않는다: 서버가 turn_end 를 받은 때라 늦을 수 있다(리뷰 #142 r1: 첫 요청 전에 뜬 파드, 1초 만의 idle 이 통과했다; r2: 늦게 저장된 done 이 실패했고 소수점을 버려 18초가 통과했다). 첫 run 뒤 둘째 접수까지 그 에이전트의 다른 run 이 뜨지 않는다(r2). 다시 물으면 새 run 의 파드가 같은 볼륨 요청(이름과 UID)으로 뜨고 답에 앞 입력이 있다.
- `stage3-isolation` (`9-isolation`, 7절 아홉째 줄): 1 이 Ready 로 본 파드에, 2 가 지우기 전에, 임시 컨테이너(`kubectl debug`, restricted, 65532)로 탐침: 그 파드의 `FACTORY_RUNNER_URL` 의 호스트·포트는 닿고, 서버 API(`factory-api.<릴리스 네임스페이스>.svc:8080`, 리뷰 #142 r1), `kubernetes.default.svc:443`, `1.1.1.1:443` 은 안 닿는다(`nc -z -w 5`: NetworkPolicy 는 버리지 거절하지 않아서 닫힘은 5초 안에 답이 없는 것). 탐침 로그를 못 읽으면 실패. 대조: 서버 네임스페이스의 파드에서 같은 탐침이 서버 API 와 API 서버에 닿아야(아니면 `못함`: 탐침이 열린 포트를 못 봄), 인터넷에도 닿아야 인터넷 차단을 판단한다(아니면 `못함`).

## How to get to it (user POV)

- CI: `.github/workflows/ci.yml` 의 `stage3` 잡. 세 이미지를 빌드해 kind 에 넣고, `runc` 를 가리키는 RuntimeClass `runtime-under-test` 를 둔다(kind 에는 Kata 가 없다. 서버 코드에 `kata` 라는 글자가 없어서 같은 코드가 돈다).
- 손으로: kind 클러스터와 이미지가 있는 셸에서, 레포 밖의 값 파일을 읽고(`set -a; . <파일>`) `.claude/skills/verify-factory/stage3 kind`.

## Driving it

- **kind.** `stage3 kind` 가 `ok   install`, `ok   connect`, `ok   1-always-up`, `ok   9-isolation`, `ok   2-pod-deleted-comes-back`, `ok   3-full-evicts-idle`, `ok   4-all-busy-waits`, `ok   5-always-past-limit`, 그리고 `ok   install-2`, `ok   connect`, `ok   6-on-demand-sleeps-same-folder` 와 exit 0.
- **대조 (CI `stage3` 잡의 contrasts).** 핸들러가 없는 RuntimeClass(`runtime-missing`)로: `FAIL 1-always-up: 파드 … 가 Ready 가 안 됨`, `못함 2-pod-deleted-comes-back`, `ok   5-always-past-limit`, 9·3·4·6 은 `못함`, exit 1. 변이 factoryd(지워진 파드를 못 봄, `always` 한도 하나 넘김, 내리지 않음, 쉬게 하지 않음)와 에이전트 네임스페이스에 NetworkPolicy 가 없는 차트로: `ok   1-always-up`, `FAIL 2-…: 120초 안에 … pod_gone 이 없음`, `FAIL 3-…: 120초 안에 s3-od-c 의 턴 … 이 안 끝남`, `FAIL 4-…: 120초 안에 slow 턴 둘이 running 이 안 됨`, `FAIL 5-…: 셋째 always`, `FAIL 9-…: 에이전트 파드에서: runner open api open`, `FAIL 6-…: 120초 안에 … pod_stopped idle 이 없음`, exit 1.
- **증거.** 출력 전체. 실패하면 `install` 은 helm 출력을 `  | ` 를 붙여 보인다.

## Gotchas

- 기다림은 모두 사건이다: Follow 의 기록(`Last-Event-ID: 0` 으로 처음부터 열어서, 늦게 열어도 빠짐이 없다. DB 가 이번 설치의 새것이라 가능하다), `kubectl wait --for=create`·`--for=condition=Ready`, port-forward 가 듣는다는 줄. 시간(60·120초)은 실패로 볼 한도일 뿐이다.
- 페어링 코드와 기기 토큰은 명령행에도 출력에도 안 나온다: 코드는 파일로 `factory connect` 에, 토큰은 0600 파일의 헤더로 curl 에.
- 지우는 것은 이번 실행이 만든 네임스페이스 둘뿐이고, 만든 UID 일 때만이다(릴리스 기록과 서버가 만든 파드·Secret·볼륨 요청은 그 안에 있어 같이 사라진다). CI 는 세 실행 뒤 `stage3-` 네임스페이스가 모두 지워지는 중인지 본다.
- 7절 kind 열의 나머지(폴더에 쓰기 (가)(나), 접속 전에 끝나는 파드)는 S7c 에서 이 스크립트에 더한다.
- 기록은 `await` 가 읽은 순서대로 `records` 에 한 줄씩 쌓인다. 기다림은 "이 줄 뒤의 첫 기록" 이고, 두 기록의 순서는 줄 번호로 본다 (3·4 의 `evicted` 가 `pod_started` 보다 앞, 6 의 `idle` 이 다시 물은 턴의 접수보다 앞).
- 3·4 는 한 시점이 아니라 구간을 본다. `rooms` 가 기록 파일을 처음부터 읽어 각 기록 뒤에 살아 있는 run 과 열려 있는 턴을 센다: 자리를 잡는 기록은 `pod_started` 하나, 놓는 기록은 `pod_stopped` 하나(이유가 무엇이든)이고, 턴은 마지막 `turn_state` 가 둔 자리에 있다. 3 은 c 의 턴 접수부터 a 의 `evicted` 전까지, 4 는 `capacity` 기록부터 slow-1 의 `evicted` 전까지 자리가 내내 `maxRunningPods`(스크립트의 `cap`)개로 차 있었는지 본다. 셀 수 없는 기록(모르는 종류, 시작 없는 `pod_stopped`, 접수 없이 시작하는 턴, 서버가 하지 않는 상태 변화, 서버가 쓰지 않은 것)이 있으면 ok 가 아니다.
- 3 의 "가장 오래 쉰 것"은 기록의 자리가 아니라 스케줄러가 읽는 시각으로 본다: 살아 있는 run 의 `pod_started` 의 `at` 과 끝난 턴들의 `ended_at` 가운데 늦은 것. 같으면 agent id 가 앞선 쪽이 내려간다. 그 시각이 기록에 없으면 "못 가림"으로 FAIL 이다. 3 이 넘기는 a 의 run 은 a 의 턴이 끝났을 때의 살아 있는 run 이다(첫 `pod_started` 가 아니다).
- 구간은 일부러 "퇴거 순간에 꽉 참"보다 엄격하다. 다만 always 파드가 c 의 접수 직전(4 는 `capacity` 기록 직전)이나 구간 안에서 죽고 퇴거 전에 다시 떠서, 빈 자리가 always 의 것 하나뿐이었고 퇴거 직전에는 꽉 찼으면, 서버가 옳았는지 기록으로 못 가린다(스케줄러는 always 를 먼저 띄우지만, 퇴거를 정할 때 자리가 비어 있었는지는 기록에 없다). 그때 3·4 는 `못함` 과 그 이유이고(`stage3 order` 는 exit 3), ok 도 FAIL 도 아니다. always 의 run 이 `pod_gone` 이 아닌 이유(예: `evicted`)로 끝나 빠졌으면 `못함` 이 아니라 FAIL 이다(리뷰 #146 r1). 그 빈자리를 설명하는 always run 의 `pod_gone` 기록이 없어도(앞 run 의 시작·종료가 빠짐) FAIL 이다(리뷰 #146 r2). 다른 조건이 하나라도 어긋나면 그 FAIL 이 먼저다. 기다리는 턴(3 의 c, 4 의 always-2)은 퇴거 뒤 제 파드가 뜬 다음에야, 그 에이전트의 run 이 살아 있을 때 처음 running 이어야 하고(리뷰 #146 r2: 시작 직후 `start_failed` 로 끝난 run 뒤의 running 이 통과했다), 인자로 준 턴은 모두 그 에이전트의 것이어야 한다(리뷰 #146 r1). 이 경우는 진짜 루프가 쓴 `stage3-story-always-gone.jsonl`(`TestStage3StoryAlwaysGone`)에서 `못함` 이다.
- `selftest stage3` 의 3·4 흐름은 손으로 쓴 기록이 아니다. `stage3-story.jsonl`, `stage3-story-overlap.jsonl`, `stage3-story-always-gone.jsonl`(control 루프와 store 가 실제로 쓰는 기록, `go test ./internal/control` 의 `TestStage3Story*` 가 같게 지킨다)에서 한 군데씩 바꾼 것이고, 목록은 `stage3-streams.tsv` 다. 리뷰가 찾은 흐름은 거기 한 줄씩 더한다.
