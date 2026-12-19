FROM node:22.21.1-bookworm-slim@sha256:25b3eb23a00590b7499f2a2ce939322727fcce1b15fdd69754fcd09536a3ae2c

ARG AGY_VERSION=1.6.1
ARG AGY_URL=https://storage.googleapis.com/antigravity-public/antigravity-cli/1.6.1-5833254750781440/linux-x64/cli_linux_x64.tar.gz
ARG AGY_SHA512=30b9f46b8d3574f6b264ea4599d98ef026e32b46e0bcb1605221d8e2796968adf7ab5e5fafefde73719bca5fc3cc481fdc2716061d0463c76961533e3ebcf2c0

RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates git curl bash ripgrep && \
    rm -rf /var/lib/apt/lists/*

RUN npm install -g --no-audit --no-fund @openai/codex@0.179.0 opencode-ai@1.19.6 && \
    npm cache clean --force

RUN set -eu; \
    curl -fsSL -o /tmp/agy.tar.gz "$AGY_URL"; \
    echo "$AGY_SHA512  /tmp/agy.tar.gz" | sha512sum -c -; \
    tar -xzf /tmp/agy.tar.gz -C /tmp antigravity; \
    install -m 0755 /tmp/antigravity /usr/local/bin/antigravity; \
    ln -sf /usr/local/bin/antigravity /usr/local/bin/agy; \
    rm -f /tmp/agy.tar.gz /tmp/antigravity

RUN groupadd --gid 65532 factory && \
    useradd --uid 65532 --gid 65532 --home-dir /tmp --no-create-home --shell /usr/sbin/nologin factory

WORKDIR /opt/factory-harness
COPY harness/lib/ /opt/factory-harness/lib/
COPY harness/codex/plugin.json /opt/factory-harness/codex/plugin.json
COPY harness/codex/src/ /opt/factory-harness/codex/src/
COPY harness/omo/plugin.json harness/omo/plugin.agy.json /opt/factory-harness/omo/
COPY harness/omo/src/ /opt/factory-harness/omo/src/
RUN printf '#!/bin/sh\nexec node /opt/factory-harness/lib/cli.mjs "$@"\n' > /opt/factory-harness/plugin && \
    chmod 0755 /opt/factory-harness/plugin /opt/factory-harness/lib/cli.mjs

ENV HOME=/tmp
LABEL org.opencontainers.image.source=https://github.com/popododo0720/factory
USER 65532:65532
ENTRYPOINT ["/opt/factory-harness/plugin"]
