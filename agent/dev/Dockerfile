# venture-loop dev agent: Claude Code with a Go toolchain, one dev run per Job.
# It changes code in a fresh clone and runs the local checks; it prints the
# changed files and the gateway opens the PR. It holds no gateway token and no
# GitHub credential, only the Claude token (Secret) and its task (Secret file).
FROM golang:1.24-bookworm AS go

FROM node:22-bookworm-slim
ARG CLAUDE_CODE_VERSION=2.1.332
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates git jq coreutils gzip gcc libc6-dev \
 && rm -rf /var/lib/apt/lists/* \
 && npm install -g --no-fund --no-audit "@anthropic-ai/claude-code@${CLAUDE_CODE_VERSION}" \
 && npm cache clean --force
COPY --from=go /usr/local/go /usr/local/go
COPY run.sh /opt/dev/run.sh
# node image's uid 1000; the Job runs with a read-only root and HOME on an emptyDir.
USER 1000:1000
ENV HOME=/home/agent DISABLE_AUTOUPDATER=1 PATH=/usr/local/go/bin:$PATH CGO_ENABLED=1 GOTOOLCHAIN=local
ENTRYPOINT ["/opt/dev/run.sh"]
