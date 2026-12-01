# 단계 0: 클러스터 위의 서버

단계 0 의 확인 4개 (Shared `2026-12-01-stage0-omni/verify.md`): Kata 파드와 기본 차단, `helm install` 로 서버가 뜸, TLS 없는 인그레스는 차트 렌더 실패, 밖에서 runner 포트로 못 붙음. 확인마다 대조(같은 자리에서 "되는 것")가 있고, 대조가 빠진 통과는 통과가 아니다. 도구는 `fv` 가 아니라 이 디렉터리의 `stage0` 이다. 자리가 둘이다:

- `stage0 render [CHART [FLUX]]`: 클러스터 없이. 확인 3 과 4(가). `helm` 과 `go` 로 `go test -run '^TestChart$' ./internal/deploycheck` 를 돈다. 기본은 이 checkout 의 `charts/factory` 와 `clusters/factory/flux`.
- `stage0 cluster [1] [2] [4]`: factory 클러스터에서. 확인 1, 2 의 클러스터 몫, 4(나), 4(다). `KUBECONFIG` 가 그 클러스터의 kubeconfig 파일이어야 한다.

줄마다 `ok   이름`, `FAIL 이름: …`, `못함 이름: …` (여기서 못 돈 것, 통과 아님). 끝 줄이 `stage0: ok 아닌 것 N (FAIL …, 못함 …)`. exit 0 은 전부 돌고 전부 맞을 때만, 1 은 FAIL, 3 은 FAIL 없이 못함, 2 는 아무것도 안 돎(클러스터 없음, 다른 클러스터, 도구 없음, 사용법).

## Sub-features

- `stage0-no-cluster`: 클러스터 없이 `stage0 cluster` 는 `클러스터 없음` 으로 exit 2. `KUBECONFIG` 가 없거나 파일이 아니면 `kubectl` 을 한 번도 안 부른다(`~/.kube/config` 의 현재 컨텍스트에 기대지 않는다). 노드를 못 읽어도 `클러스터 없음`. 노드 InternalIP 가 `192.168.200.230` 하나가 아니면 `다른 클러스터` 로 exit 2 이고 그때까지 부른 것은 `get nodes` 뿐이다. 맞으면 그 뒤의 모든 호출이 가드가 읽은 kubeconfig 의 복사본으로 가고, 복사본은 끝나면 지워진다.
- `stage0-render`: 확인 3 과 4(가) (`TestChart`). 기본 렌더가 클러스터 밖으로 포트를 여는 것(`NodePort`·`LoadBalancer` 값, `hostPort`·`hostNetwork`·`nodePort`·`externalIPs` 필드, 어느 깊이든)이 없음. 인그레스를 켜고 `tlsSecretName` 이 없거나 빈칸이면 렌더 실패, 표준 오류에 `tlsSecretName`. 대조: `tlsSecretName=factory-tls` 면 렌더되고 `Ingress` 하나, 뒤가 모두 `factory-api`, 여는 것 없음. flux 디렉터리가 있으면 그 HelmRelease 의 값으로 다시 렌더해서 같은 검사, 그리고 flux 파일 전체에서 ClusterIP 가 아닌 서비스는 `factory-api-lan` 하나(NodePort, 포트 하나, `nodePort` 만)이고 그 `targetPort` 를 렌더된 파드까지 따라가면 컨테이너 포트 8080 이다. 다른 것이 여는 것은 없다.
- `stage0-kata` (확인 1): Kata 파드의 `uname -r` 이 노드 커널과 다름. 대조: `runtimeClassName` 없는 파드는 노드와 같음. `factory-agents` 의 Kata 파드에서 인터넷(`1.1.1.1:80`), DNS, API 서버(노드 6443), 서버 API(서비스, 파드 IP) 다섯이 막힘. 대조: `stage0-probe`(정책 없음)의 Kata 파드에서는 다섯 다 닿음. `stage0-probe` 에서 `factory-agents` 파드로 `ping` 은 막힘. 대조: `stage0-probe` 파드 둘 사이 `ping` 은 됨.
- `stage0-install` (확인 2, 클러스터 몫): HelmRelease `factory` 가 Ready. 대조: 토큰 없는 `GET /api/v1/agents` 가 `http://192.168.200.230:30080` 에서 401. 파드의 `factoryd pair` 코드로 `factory connect --allow-http`, `agent create`, `agent ls` 에 그 에이전트. `factory-server-0` 을 지우고 새 파드가 Ready 가 된 뒤 다시 연결 없이 `agent ls` 에 같은 에이전트. PV `factory-server-data` 가 `Bound 30Gi`. `TALOSCONFIG` 와 `talosctl` 이 있으면 `volumestatus u-factory-server` 가 ready.
- `stage0-runner-closed` (확인 4 의 (나)·(다)): (나) 여기(집 안 기기)에서 30080 이 401(대조), 노드의 30000~32767·8080·8081 중 열린 것은 30080 하나. 관리자 권한이 있으면 `ip route add $SRV/32 via` 노드 뒤 서버 파드 IP 의 8080 만 닿고 8081 은 안 닿음(8080 이 대조: 안 닿으면 경로가 안 먹은 것), 경로는 끝에 지움. (다) `stage0-probe` 에서 runner 포트가 서비스로도 파드 IP 로도 막힘, 대조: 같은 파드에서 API 8080 은 닿음. 대조: `factory-agents` 에 "서버 8081 로 나가도 됨" 정책을 잠깐 넣으면 거기서 8081 이 닿고, 지우면 다시 막힘. 끝에 `factory-agents` 의 정책은 `default-deny` 하나, 시험 파드와 `stage0-probe` 는 없음.

## How to get to it (user POV)

- 클러스터 없이: `.claude/skills/verify-factory/stage0 render` (R2 전에는 Shared 의 `sketch/charts/factory` 와 `sketch/clusters/factory/flux` 를 인자로).
- 클러스터에서 (C3): `omnictl kubeconfig --cluster factory …` 로 따로 받은 파일을 `KUBECONFIG` 로, `.claude/skills/verify-factory/stage0 cluster`. 집 안 기기(OpenBot 서버 `192.168.200.52`)에서 돈다.

## Driving it

Preconditions: `render` 는 `go`, `helm` (`FACTORY_HELM` 이나 PATH). `cluster` 는 `kubectl`, `curl`, `jq`, `go` (factory CLI 를 이 checkout 에서 빌드), `python3` (포트 훑기). 4(나)의 파드 IP 줄은 root, 확인 2 의 볼륨 줄은 `TALOSCONFIG` 와 `talosctl`.

- **렌더.** `s=.claude/skills/verify-factory/stage0`, `FACTORY_HELM=… $s render CHART FLUX` 가 `ok   3-and-4ga-render` 와 exit 0. flux 디렉터리가 없으면 `못함 4ga-flux` 와 exit 3. 차트가 없으면 `차트 없음`, helm 이 없으면 `helm 없음`, 둘 다 exit 2. 규칙 자체(나쁜 매니페스트를 잡는지)는 `go test ./internal/deploycheck` 의 `TestRenderOpens`·`TestIngressBackends`·`TestFluxOpens` 가 CI 에서 돈다.
- **클러스터 없음.** `KUBECONFIG` 없이 `$s cluster` 가 `클러스터 없음` 과 exit 2.
- **클러스터.** `KUBECONFIG=… $s cluster` 가 위 Sub-features 의 이름마다 `ok` 한 줄과 exit 0. 시험용 이름은 `stage0-probe` 네임스페이스, `factory-agents` 의 `kata-probe` 파드, 정책 `stage0-probe-runner`: 시작할 때 남은 것을 지우고 끝날 때(실패해도) 지운다.
- **증거.** 출력 전체. `render` 는 `go test -v` 출력을 `  | ` 를 붙여 그대로 보인다.

## Gotchas

- `stage0 cluster` 의 명령은 클러스터에서 돌려 본 적이 없다 (클러스터가 아직 없다). C3 에서 처음 돈다. busybox `wget -S --spider` 가 HTTP 답(401, 301, API 서버의 400)을 "닿음" 으로 본다는 것, `nslookup`·`ping` 의 종료 코드가 그 판단이다. 안 맞으면 C3 에서 고친다.
- verify.md 의 인터넷 확인은 `wget http://1.1.1.1` 이었다. 여기서는 HTTP 답 한 줄이 보이면 닿은 것으로 본다(301 뒤 https 로 못 가도). 실패를 "막힘" 으로 읽지 않으려고 파드 안의 결과는 `REACHED`·`BLOCKED` 로만 받고, `exec` 자체가 실패한 답은 FAIL 이다.
- 확인 2 는 서버 파드를 지운다(데이터는 볼륨에 남는다). 에이전트 `stage0-<시각>` 이 남는다: 에이전트를 지우는 API 가 아직 없다. 기기 `stage0-verify` 는 끝에 스스로 해지한다.
- 확인 2 의 CI 몫(kind 에 설치, `factoryd:none` 대조)과 `render` 를 CI 에서 돌리는 것은 R2 다. 지금 `TestChart` 는 레포에 `charts/factory` 가 없어서 건너뛴다. 생기면 기본으로 돌고, CI(`CI` 변수)에 helm 이 없으면 실패한다.
- 4(나)의 파드 IP 줄은 root 가 아니면 `못함` 이다. (다)로 대신하지 않는다. 경로는 그 파드 IP 하나(`/32`)에만 걸고, 이 기기가 노드면 걸지 않는다.
- Kata 파드 메모리 같이 재기(verify.md "같이 재 둘 것")는 확인이 아니라 스크립트에 없다.
