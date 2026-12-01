# The factoryd server image: one static binary on distroless, no shell, user
# 65532. The chart runs it with `serve` and its flags; an operator runs
# `kubectl exec <pod> -- factoryd pair --db /data/factory.db`.
#
# Same source, same image: the bases are pinned by digest, the build is
# -trimpath with no build id or VCS stamp, and CI builds on a pinned BuildKit
# with SOURCE_DATE_EPOCH=0 and rewrite-timestamp, so the date is not the
# commit's. .github/workflows/image.yml builds it twice and compares the
# digests, then pushes that archive; build/image-test.sh runs it.
#
# Build from the repository root:
#   docker buildx build -f build/factoryd.Dockerfile .

FROM golang:1.27.4-trixie@sha256:0265811751813d84b20ece57dc7af6c2f9832595c5e8dc3d138f05aca9f9bf28 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY internal/ internal/
COPY proto/ proto/
RUN CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags='-s -w -buildid=' \
      -o /out/usr/local/bin/factoryd ./cmd/factoryd \
 && mkdir -p /out/data

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/usr/local/bin/factoryd /usr/local/bin/factoryd
# The data directory for a run without a volume. A cluster mounts its volume
# here and the chart's fsGroup makes it writable.
COPY --from=build --chown=65532:65532 /out/data /data
# Links the GHCR package to this repository. It does not make it public.
LABEL org.opencontainers.image.source=https://github.com/popododo0720/factory
USER 65532:65532
EXPOSE 8080 8081
ENTRYPOINT ["/usr/local/bin/factoryd"]
