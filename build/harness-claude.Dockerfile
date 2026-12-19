FROM node:22.21.1-bookworm-slim@sha256:25b3eb23a00590b7499f2a2ce939322727fcce1b15fdd69754fcd09536a3ae2c

RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates git bash && \
    rm -rf /var/lib/apt/lists/*

RUN npm install -g --no-audit --no-fund @anthropic-ai/claude-code@2.1.353 && \
    npm cache clean --force

RUN groupadd --gid 65532 factory && \
    useradd --uid 65532 --gid 65532 --home-dir /tmp --no-create-home --shell /usr/sbin/nologin factory

WORKDIR /opt/factory-harness
COPY harness/lib/ /opt/factory-harness/lib/
COPY harness/claude/plugin.json /opt/factory-harness/claude/plugin.json
COPY harness/claude/src/ /opt/factory-harness/claude/src/
RUN printf '#!/bin/sh\nexec node /opt/factory-harness/lib/cli.mjs "$@"\n' > /opt/factory-harness/plugin && \
    chmod 0755 /opt/factory-harness/plugin /opt/factory-harness/lib/cli.mjs

ENV HOME=/tmp
ENV FACTORY_ENABLE_OPTIONAL_PLUGINS=1
LABEL org.opencontainers.image.source=https://github.com/popododo0720/factory
USER 65532:65532
ENTRYPOINT ["/opt/factory-harness/plugin"]
