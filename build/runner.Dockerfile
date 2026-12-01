# The runner image (stage 3 S5): what an agent pod's init container runs.
# It holds the runner, one static binary at /factory-runner, and a cp on
# PATH, and nothing else: no shell, user 65532. compute.BuildPod's init
# container runs `cp /factory-runner /factory/runner/factory-runner` in it,
# into the pod's emptyDir; the harness's container then starts that copy as
# `factory-runner -- <adapter command>` (Shared stage3-pods rationale 4).
# The copy keeps the file's mode, so the runner stays executable.
#
# The cp is build/cp, a static binary that copies one file and does nothing
# else (a multi-call busybox under that name would also be a shell).
# build/image-test.sh checks that the image's programs are these two Go
# mains and no other, and that the copy runs.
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
COPY build/cp/ build/cp/
RUN CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags='-s -w -buildid=' \
      -o /out/factory-runner ./cmd/factory-runner && \
    CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags='-s -w -buildid=' \
      -o /out/cp ./build/cp

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build --chmod=0755 /out/factory-runner /factory-runner
COPY --from=build --chmod=0755 /out/cp /usr/bin/cp
LABEL org.opencontainers.image.source=https://github.com/popododo0720/factory
USER 65532:65532
ENTRYPOINT ["/usr/bin/cp"]
