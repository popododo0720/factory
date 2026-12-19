FROM node:22.21.1-bookworm-slim@sha256:25b3eb23a00590b7499f2a2ce939322727fcce1b15fdd69754fcd09536a3ae2c

RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates git bash && \
    rm -rf /var/lib/apt/lists/*

RUN groupadd --gid 65532 factory && \
    useradd --uid 65532 --gid 65532 --home-dir /tmp --no-create-home --shell /usr/sbin/nologin factory

WORKDIR /opt/factory-harness/pi
COPY harness/pi/package.json harness/pi/package-lock.json ./
RUN npm ci --omit=dev --no-audit --no-fund && npm cache clean --force

COPY harness/lib/ /opt/factory-harness/lib/
COPY harness/pi/plugin.json /opt/factory-harness/pi/plugin.json
COPY harness/pi/src/ /opt/factory-harness/pi/src/
COPY --chmod=0755 harness/pi/adapter /opt/factory-harness/pi/adapter
RUN printf '#!/bin/sh\nexec node /opt/factory-harness/lib/cli.mjs "$@"\n' > /opt/factory-harness/plugin && \
    chmod 0755 /opt/factory-harness/plugin /opt/factory-harness/lib/cli.mjs

ENV HOME=/tmp
LABEL org.opencontainers.image.source=https://github.com/popododo0720/factory
USER 65532:65532
ENTRYPOINT ["/opt/factory-harness/plugin"]
