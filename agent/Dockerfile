# venture-loop agent: Claude Code, headless, one run per Job.
# The run talks to the world only through the gateway's MCP tools (writes) and
# read-only fetches (web, the public experiments repo). It holds no credential
# but its own per-run gateway token and the Claude token, both from Secrets.
FROM node:22-bookworm-slim
ARG CLAUDE_CODE_VERSION=2.1.332
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates git jq coreutils \
 && rm -rf /var/lib/apt/lists/* \
 && npm install -g --no-fund --no-audit "@anthropic-ai/claude-code@${CLAUDE_CODE_VERSION}" \
 && npm cache clean --force
COPY run.sh /opt/agent/run.sh
COPY PLAYBOOK.md /opt/agent/PLAYBOOK.md
# node image's uid 1000; the Job runs with a read-only root and HOME on an emptyDir.
USER 1000:1000
ENV HOME=/home/agent DISABLE_AUTOUPDATER=1
ENTRYPOINT ["/opt/agent/run.sh"]
