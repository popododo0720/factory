# The check harness image (stage 3 S5): proto/adapter/fakeadapter, the
# adapter the e2e tests and fv drive, as a harness image a pod can run.
# compute.BuildPod runs it as `/factory/runner/factory-runner --
# /usr/local/bin/fakeadapter` (the config's adapter command): the runner
# comes from the runner image through the pod's emptyDir. No shell, user
# 65532. build/image-test.sh runs `factory adapter-test` against the binary
# inside it and a whole turn through a pod made of the two images.
#
# Built like factoryd.Dockerfile. From the repository root:
#   docker buildx build -f build/fakeadapter.Dockerfile .

FROM golang:1.27.4-trixie@sha256:0265811751813d84b20ece57dc7af6c2f9832595c5e8dc3d138f05aca9f9bf28 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY proto/ proto/
RUN CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags='-s -w -buildid=' \
      -o /out/fakeadapter ./proto/adapter/fakeadapter

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build --chmod=0755 /out/fakeadapter /usr/local/bin/fakeadapter
LABEL org.opencontainers.image.source=https://github.com/popododo0720/factory
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/fakeadapter"]
