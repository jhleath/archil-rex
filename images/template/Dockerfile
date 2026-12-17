# The template every rex-dispatch session is a copy of: Rex and Claude Code,
# ready to go. rex-dispatch starts new templates from this image, so making
# one takes seconds instead of minutes. Rebuilt nightly to pick up new
# releases of both.
FROM ubuntu:26.04

ENV DEBIAN_FRONTEND=noninteractive LANG=C.UTF-8
RUN apt-get update -qq \
 && apt-get install -y -qq --no-install-recommends curl ca-certificates git openssh-server sudo python3 >/dev/null \
 && rm -rf /var/lib/apt/lists/*

RUN curl -fsSL https://pkgs.superlogical.com/rex/install.sh | sh -s -- --tarball --channel preview \
 && rex version

ENV HOME=/root
RUN curl -fsSL https://claude.ai/install.sh | bash \
 && /root/.local/bin/claude --version \
 && for f in /root/.bashrc /root/.profile; do \
      grep -q "local/bin" "$f" 2>/dev/null || echo 'export PATH="$HOME/.local/bin:$PATH"' >> "$f"; \
    done

LABEL org.opencontainers.image.source=https://github.com/jhleath/archil-rex \
      org.opencontainers.image.description="rex-dispatch's session template: Rex and Claude Code"
