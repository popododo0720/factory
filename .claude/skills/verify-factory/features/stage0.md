# 단계 0: 클러스터 위의 서버

단계 0 의 확인 4개 (Shared `2026-12-01-stage0-omni/verify.md`): Kata 파드와 기본 차단, `helm install` 로 서버가 뜸, TLS 없는 인그레스는 차트 렌더 실패, 밖에서 runner 포트로 못 붙음. 확인마다 대조(같은 자리에서 "되는 것")가 있고, 대조가 빠진 통과는 통과가 아니다. 도구는 `fv` 가 아니라 이 디렉터리의 `stage0` 이다. 자리가 둘이다:

- `stage0 render [--values FILE] [--expose PATH]... [CHART]`: 클러스터 없이. 확인 3 과 4(가). `helm` 과 `go` 로 `go test -run '^TestChart$' ./internal/deploycheck` 를 돈다. 기본 차트는 이 checkout 의 `charts/factory`.
- `stage0 cluster [1] [2] [4]`: 서버를 설치한 클러스터에서. 확인 1, 2 의 클러스터 몫, 4(나), 4(다). 에이전트 네임스페이스(아래의 `factory-agents`)는 배포된 서버 설정(`factory-config` 의 `config.json`)의 `cluster.namespace` 이고, 무엇을 쓰기 전에 `build/serverconfig` 가 factoryd 처럼 읽는다(객체 하나, 키 한 번, kubectl 에서 파이프로 받은 바이트 그대로). 확인 2 의 하네스(첫 하네스)도 기기를 만들기 전에 그렇게 읽어 이름 그대로 넘긴다. 없거나 네임스페이스 이름 하나가 아니거나 서버의 네임스페이스면 읽기만 하고 exit 2. 그래서 `go` 가 있어야 한다.

이 환경의 값(노드 주소, API 주소, 값 파일, 차트 옆에 넣는 매니페스트)은 레포에 두지 않는다. 레포 밖의 파일에 두고 실행할 때 준다: `render` 는 인자로, `cluster` 는 환경 변수로 (`set -a; . <레포 밖의 파일>; set +a`). 아래의 주소는 예시(RFC 5737)다.

줄마다 `ok   이름`, `FAIL 이름: …`, `못함 이름: …` (여기서 못 돈 것, 통과 아님). 끝 줄이 `stage0: ok 아닌 것 N (FAIL …, 못함 …)`. exit 0 은 전부 돌고 전부 맞을 때만, 1 은 FAIL, 3 은 FAIL 없이 못함, 2 는 아무것도 안 돎(클러스터 없음, 다른 클러스터, 값이나 도구 없음, 사용법).

## Sub-features

- `stage0-no-cluster`: 클러스터 없이 `stage0 cluster` 는 `클러스터 없음` 으로 exit 2. `KUBECONFIG` 가 없거나 파일이 아니면, 또는 `STAGE0_NODE_IP`·`STAGE0_API` 가 없으면(`환경 값 없음`) `kubectl` 을 한 번도 안 부른다(`~/.kube/config` 의 현재 컨텍스트에 기대지 않는다). 노드를 못 읽어도 `클러스터 없음`. 노드 InternalIP 가 `STAGE0_NODE_IP` 하나가 아니면 `다른 클러스터` 로 exit 2 이고 그때까지 부른 것은 `get nodes` 뿐이다. 맞으면 그 뒤의 모든 호출이 가드가 읽은 kubeconfig 의 복사본으로 가고, 복사본은 끝나면 지워진다. 지우는 것은 이번 실행이 만든 것뿐이다: 이름마다 실행 id 가 붙고(`stage0: 이번 실행의 이름: …`), 만들기에 성공한 것만 적어 두었다가 지운다.
- `stage0-render`: 확인 3 과 4(가) (`TestChart`). 기본 렌더와 값 파일로 한 렌더에 클러스터 밖으로 포트를 여는 것(`NodePort`·`LoadBalancer` 값, `hostPort`·`hostNetwork`·`nodePort`·`externalIPs` 필드, 어느 깊이든)이 없음. 인그레스를 켜고 `tlsSecretName` 이 없거나 빈칸이면 렌더 실패, 표준 오류에 `tlsSecretName`. 대조: `tlsSecretName=factory-tls` 면 렌더되고 `Ingress` 하나, 뒤가 모두 `factory-api` 이고, 그 포트를 서비스와 파드까지 따라가면 컨테이너 포트 8080. 서비스는 인그레스와 같은 네임스페이스의 것만, 파드는 서비스와 같은 네임스페이스의 것만 본다(다른 네임스페이스의 같은 이름은 그것이 아니다). 차트는 설치될 네임스페이스(`STAGE0_NAMESPACE`, 기본 `factory`)로 렌더하고, 네임스페이스를 안 적은 차트 객체는 거기 있는 것으로 본다. 차트 옆 매니페스트의 네임스페이스에 사는 객체는 네임스페이스를 적어야 한다(`kubectl apply` 는 안 적은 것을 kubeconfig 컨텍스트의 네임스페이스에 둔다). 매니페스트는 `kubectl apply -f` 가 읽는 대로 읽는다: `.yaml`·`.yml`·`.json`, `List` 는 그 항목들. 서비스가 고르는 파드는 렌더와 매니페스트를 합쳐서 찾는다(같이 설치되니까: 매니페스트의 파드가 같은 라벨이면 그것도 골린다). 파드는 Pod 와 Deployment·StatefulSet·DaemonSet·ReplicaSet·ReplicationController·Job·CronJob 의 파드 템플릿이고, 그 밖의 종류가 컨테이너를 가지면 모르는 것이라 실패다. 값 파일 렌더는 설치와 같게 그 값만으로 한다(이미지를 덮어쓰지 않는다; 기본 렌더와 TLS 대조만 예시 이미지). 차트 옆에 넣는 매니페스트(`--expose`)에서 NodePort·LoadBalancer 서비스는 포트 하나이고 그 `targetPort` 를 값 파일로 한 렌더의 파드까지 따라가면 8080 이다(이름이 `api` 여도 8081 로 가면 잡는다). 그 밖에 여는 것은 없다. `--values`·`--expose` 가 없으면 그 몫은 `못함`.
- `stage0-kata` (확인 1): Kata 파드의 `uname -r` 이 노드 커널과 다름. 대조: `runtimeClassName` 없는 파드는 노드와 같음. `factory-agents` 의 Kata 파드에서 인터넷(`1.1.1.1:80`), API 서버(노드 6443), 서버 API(서비스, 파드 IP) 넷이 막힘. 대조: 정책 없는 `stage0-probe-<id>` 의 Kata 파드에서는 넷 다 닿음. DNS 는 닿음(단계 3 S6 부터 차트가 에이전트 파드에 서버의 runner 포트와 클러스터 DNS 만 연다). 거기서 `factory-agents` 파드로 `ping` 은 막힘. 대조: 같은 네임스페이스 파드 둘 사이 `ping` 은 됨.
- `stage0-install` (확인 2, 클러스터 몫): 서버 StatefulSet `factory-server` 가 Ready 1. 대조: 토큰 없는 `GET $STAGE0_API/api/v1/agents` 가 401. 파드의 `factoryd pair` 코드로 `factory connect --allow-http`, 서버 설정(`factory-config` 의 `config.json`)의 첫 하네스로 `agent create`, `agent ls` 에 그 에이전트. `factory-server-0` 을 지우고 새 파드가 Ready 가 된 뒤 다시 연결 없이 `agent ls` 에 같은 에이전트. `STAGE0_PV` 가 있으면 그 PV 가 `Bound` 이고 크기가 `STAGE0_PV_SIZE`. `STAGE0_TALOS_VOLUME`·`TALOSCONFIG`·`talosctl` 이 있으면 그 볼륨이 ready.
- `stage0-runner-closed` (확인 4 의 (나)·(다)): (나) 여기(집 안 기기)에서 API 가 401(대조), 노드의 30000~32767·8080·8081 중 열린 것은 API 포트 하나(API 가 노드의 그 범위에 있을 때; 아니면 없음). 관리자 권한이 있으면 `ip route add <서버 파드 IP>/32 via <노드>` 뒤 파드 IP 의 8080 만 닿고 8081 은 안 닿음(8080 이 대조: 안 닿으면 경로가 안 먹은 것), 경로는 끝에(실패해도) 지움. (다) `stage0-probe-<id>` 에서 runner 포트가 서비스로도 파드 IP 로도 막힘, 대조: 같은 파드에서 API 8080 은 닿음. 대조: `factory-agents` 의 이번 실행 파드에서는 8081 이 파드 IP 로도 서비스로도 닿음(차트의 `to-the-runner-port` 정책, 단계 3 S6). 끝에 이번 실행의 것은 다 없고 `default-deny` 는 그대로.

## How to get to it (user POV)

- 클러스터 없이: `.claude/skills/verify-factory/stage0 render --values <환경 폴더>/values.yaml --expose <환경 폴더>/manifests [차트]`. `--expose` 에는 환경 폴더 통째가 아니라 쿠버네티스 매니페스트만 든 `manifests/` 를 준다(폴더에는 Omni 템플릿, Cilium 값처럼 매니페스트가 아닌 파일도 있다). R2 전에는 차트로 Shared 의 `sketch/repo/charts/factory`.
- 클러스터에서 (C3): 레포 밖의 환경 파일을 읽은 셸에서 `.claude/skills/verify-factory/stage0 cluster`. 집 안 기기에서 돈다.

## Driving it

Preconditions: `render` 는 `go`, `helm` (`FACTORY_HELM` 이나 PATH). `cluster` 는 `kubectl`, `curl`, `jq`, `go` (factory CLI 를 이 checkout 에서 빌드), `python3` (포트 훑기), 그리고 환경 변수 `KUBECONFIG` (파일), `STAGE0_NODE_IP` (예: `192.0.2.10`), `STAGE0_API` (예: `http://192.0.2.10:30999`). 고를 수 있는 것: `STAGE0_NAMESPACE` (기본 `factory`), `STAGE0_PV`·`STAGE0_PV_SIZE`, `STAGE0_TALOS_VOLUME` (+ `TALOSCONFIG`). 4(나)의 파드 IP 줄은 root.

- **렌더.** `s=.claude/skills/verify-factory/stage0`, `FACTORY_HELM=… $s render --values <환경 폴더>/values.yaml --expose <환경 폴더>/manifests CHART` 가 `ok   3-and-4ga-render` 와 exit 0. 값 파일이나 매니페스트가 없으면 `못함 4ga-values`·`못함 4ga-expose` 와 exit 3. 차트가 없으면 `차트 없음`, helm 이 없으면 `helm 없음`, 둘 다 exit 2. `go test` 가 실패하면 PASS 줄이 있어도 FAIL. 규칙 자체(나쁜 매니페스트를 잡는지)는 `go test ./internal/deploycheck` 의 `TestRenderOpens`·`TestIngressBackends`·`TestExposeOpens` 가 CI 에서 돈다.
- **클러스터 없음.** `KUBECONFIG` 없이 `$s cluster` 가 `클러스터 없음` 과 exit 2.
- **클러스터.** 환경 파일을 읽은 셸에서 `$s cluster` 가 위 Sub-features 의 이름마다 `ok` 한 줄과 exit 0.
- **증거.** 출력 전체. `render` 는 `go test -v` 출력을 `  | ` 를 붙여 그대로 보인다.

## Gotchas

- `stage0 cluster` 는 C3 에서 실제 클러스터로 처음 돌았다(main `70e25d4` 의 스크립트, Shared/factory-env/factory/proof.md "C3"). `1 2 4` 를 함께 돌리자 4(다)가 확인 2 전에 읽은 서버 파드 IP 로 가서 `4da-contrast-agents` 가 실패했고, 이 문서의 지금 스크립트는 그것을 고친 것이다: 고친 뒤 클러스터에서 다시 돌린 적은 아직 없다(merge 뒤). busybox `wget -S --spider` 가 HTTP 답(401, 301, API 서버의 400)을 "닿음" 으로 본다는 것, `nslookup`·`ping` 의 종료 코드가 그 판단이다.
- verify.md 의 인터넷 확인은 `wget http://1.1.1.1` 이었다. 여기서는 HTTP 답 한 줄이 보이면 닿은 것으로 본다(301 뒤 https 로 못 가도). 파드 안의 결과는 `REACHED`·`BLOCKED` 로만 받고, `exec` 나 다른 관찰 명령이 실패하면 그 답은 `ERROR …` 라 어느 확인도 통과하지 않는다.
- 확인 2 는 서버 파드를 지운다(데이터는 볼륨에 남는다). 새 파드는 IP 가 다르다: 서버 파드 IP 를 쓰는 확인(1, 4)은 그 확인 안에서 IP 를 다시 읽는다(C3 에서 `1 2 4` 를 함께 돌리자 4(다)가 옛 IP 로 가서 `4da-contrast-agents` 가 실패했다).
- 시험 에이전트 `stage0-<id>` 는 서버 DB 에 남는다: 정리 단계도 지우지 않는다(에이전트를 지우는 API·CLI 가 아직 없다). 돌릴 때마다 하나씩 `factory agent ls` 에 쌓인다. 기기 `stage0-<id>` 는 끝에 스스로 해지한다.
- 확인 2 의 CI 몫(kind 에 설치, 없는 이미지 대조)과 `render` 를 CI 에서 돌리는 것은 R2 다. 지금 `TestChart` 는 레포에 `charts/factory` 가 없어서 건너뛴다. 생기면 기본으로 돌고, CI(`CI` 변수)에 helm 이 없으면 실패한다.
- 4(나)의 파드 IP 줄은 root 가 아니면 `못함` 이다. (다)로 대신하지 않는다. 경로는 그 파드 IP 하나(`/32`)에만 걸고, 이 기기가 노드면 걸지 않는다.
- Kata 파드 메모리 같이 재기(verify.md "같이 재 둘 것")는 확인이 아니라 스크립트에 없다.
