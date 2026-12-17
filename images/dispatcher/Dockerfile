# The rex-dispatch sandbox: rex-dispatch, Rex, and the Archil CLI it makes
# sandboxes with. install.sh starts the sandbox from this image, so setting
# up is mostly starting the service.
FROM ubuntu:26.04

ENV DEBIAN_FRONTEND=noninteractive LANG=C.UTF-8
RUN apt-get update -qq \
 && apt-get install -y -qq curl ca-certificates openssh-client nodejs npm python3 >/dev/null \
 && rm -rf /var/lib/apt/lists/*

# Sandboxes have the Archil disk client at /usr/local/bin/archil, so the CLI
# goes in a place of its own.
RUN npm install -g --silent --prefix /opt/archil-cli archil \
 && /opt/archil-cli/bin/archil --version

RUN curl -fsSL https://pkgs.superlogical.com/rex/install.sh | sh -s -- --tarball --channel preview \
 && rex version

# The latest release, as install.sh would download it.
ARG REPO=jhleath/archil-rex
RUN curl -fsSL -o /usr/local/bin/rex-dispatch \
      "https://github.com/$REPO/releases/latest/download/rex-dispatch-linux-amd64" \
 && chmod 755 /usr/local/bin/rex-dispatch \
 && rex-dispatch -h 2>&1 | head -1

LABEL org.opencontainers.image.source=https://github.com/jhleath/archil-rex \
      org.opencontainers.image.description="The rex-dispatch sandbox: rex-dispatch, Rex and the Archil CLI"
