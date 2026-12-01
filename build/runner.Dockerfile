# The runner image (stage 3 S5): what an agent pod's init container runs.
# It holds the runner, one static binary at /factory-runner, and a cp on
# PATH, and nothing else: no shell, user 65532. compute.BuildPod's init
# container runs `cp /factory-runner /factory/runner/factory-runner` in it,
# into the pod's emptyDir; the harness's container then starts that copy as
# `factory-runner -- <adapter command>` (Shared stage3-pods rationale 4).
# The copy keeps the file's mode, so the runner stays executable.
#
# The cp is busybox's static binary under the name cp: it runs as cp alone
# (busybox picks the applet by the name it is started as, and nothing here
# names it otherwise). build/image-test.sh checks that the image's
# executables are these two and that the copy runs.
#
# Built like factoryd.Dockerfile (pinned bases, -trimpath, no build id;
# .github/workflows/image.yml builds it twice and compares). From the
# repository root:
#   docker buildx build -f build/runner.Dockerfile .

FROM golang:1.27.4-trixie@sha256:0265811751813d84b20ece57dc7af6c2f9832595c5e8dc3d138f05aca9f9bf28 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY internal/ internal/
COPY proto/ proto/
RUN CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags='-s -w -buildid=' \
      -o /out/factory-runner ./cmd/factory-runner

FROM busybox:1.37.0-musl@sha256:f6a95d611e0a8780fabdb2aec43e31275b2720dfefa3e41b16835bfc42454478 AS busybox

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build --chmod=0755 /out/factory-runner /factory-runner
COPY --from=busybox --chmod=0755 /bin/busybox /usr/bin/cp
LABEL org.opencontainers.image.source=https://github.com/popododo0720/factory
USER 65532:65532
ENTRYPOINT ["/usr/bin/cp"]
