#!/usr/bin/env bash
# USAGE SKETCH. This is what the design was derived from; nothing here runs yet.

# --- Human, once: install ------------------------------------------------------------
# Prerequisites on the cluster (not in the chart): Kata RuntimeClass, Cilium, External Secrets.
helm install factory charts/factory -f values.yaml   # or a Flux HelmRelease pointing at the same chart

# --- Human, once per client: connect (CLI, desktop app and phone all work the same) ---
kubectl -n factory exec factory-0 -- factoryd pair   # first client only: prints a one-time code (10 min) and a QR
factory connect https://factory.example.com --code K7QD-2M9X --name "laptop cli"
factory device pair                                  # from a connected client: code + QR for the next one
#   desktop app / phone: type the server address and the code, or scan the QR. Done.
factory device ls                                    # every paired client, last seen
factory device revoke dv_02                          # lost phone: that client stops at once, the others stay

factory login add --harness pi --group claude        # creates the login and its keeper pod
factory login open lg_01                             # prints: kubectl exec -it … -- pi   (then /login)
                                                     # log in once; every pi pod of the group gets short-lived tokens

# --- Human: the main agents ----------------------------------------------------------
factory agent create lead \
  --harness pi --model anthropic/claude-opus-5-5 \
  --pod always \
  --login-group claude --secret git-token \
  --spawn-disposable yes --spawn-standing yes \
  --instructions @lead.md                            # main agent: its pod is always running

factory agent create builder --parent lead \
  --pod always --instructions @builder.md            # a bot that mints other bots, like Eggbot
                                                     # harness, grants and spawn rights omitted = the parent's

factory agent create scout --parent lead \
  --pod on-demand --spawn-disposable approval --spawn-standing no \
  --instructions @scout.md                           # may use a disposable helper only with approval

factory ask lead "vws 레포 이슈 12번 고쳐줘"          # streams steps and tool calls, prints the answer
factory ask lead "테스트도 추가해"                    # same conversation; --new starts a fresh one
factory agent set lead --model anthropic/claude-sonnet-5-5   # applies from lead's next turn, no restart
factory agent restart lead                           # only needed to pick up a rotated Secret
factory agent ls                                     # tree, with status: asleep/starting/idle/working/waiting
factory log tu_01                                    # Turn > Step > Tool call, with tokens and durations
factory audit lead --subtree                         # every record: who sent what, prompt/tool/model changes, pods

# --- Inside the lead's pod (the agent runs these through its shell tool) --------------
factory spawn reviewer --pod on-demand --instructions "PR 리뷰만 한다"   # kept sub-agent, pod only while working
factory ask reviewer "PR 31 봐줘"                                       # blocks, prints reviewer's answer
factory ask reviewer "수정본 다시 봐줘"                                  # same agent, conversation continues

factory run clicker --instructions "브라우저로 확인만 한다" \
  "결제 화면이 뜨는지 확인하고 스크린샷 남겨"          # disposable: one task, prints the answer,
                                                     # then the agent, its pod and its volume are deleted
factory run cc --harness claude-code "…"             # works only if claude-code is in the chart values
factory ls                                           # only its own subtree

# --- Inside the builder's pod: mint a new standing bot ---------------------------------
factory spawn release-bot --pod on-demand --instructions @release-bot.md   # Standing: yes -> created at once
#   --pod always is refused once maxAlwaysOnPods is reached

# --- Inside the scout's pod: a disposable needs approval -------------------------------
factory run tmp-scraper --instructions "…" "이 페이지 3개 긁어서 표로"
#   -> "waiting for approval ap_07"; blocks until decided, then runs and is deleted.
#   The approver is the nearest agent above scout that may create disposables freely: lead.
#   If scout's own turn ends or scout is deleted first, ap_07 is cancelled.

# --- Inside the lead's pod: deciding --------------------------------------------------
# If lead is waiting on scout, its `factory ask scout …` returns early:
#   "turn tu_31 still running; approval ap_07 needs you: scout wants a disposable 'tmp-scraper' …"
factory approve ap_07                                # or: factory deny ap_07 --reason "…"
factory wait tu_31                                   # go back to waiting for scout's answer
# If lead is not waiting on anything, the same notice arrives as a message from the system.
factory approvals                                    # pending requests addressed to me

# --- Plugin author (Claude Code and others are never shipped by the core) ---------------
factory adapter-test -- /usr/local/bin/claude-adapter   # conformance check, no cluster needed
# then: add the harness under `harnesses:` in values.yaml and `helm upgrade`
