# Hutch's default image: projects without a Dockerfile use it, and most project
# Dockerfiles start FROM it. Hutch's layer (hutch-guest, its init, the dev user) is
# added on top of whatever image a template uses.
FROM ubuntu:24.04@sha256:24737cef17f4e22b1977df7d9a05e77c4e28b7da5b8911f8d8ccda136bf3573c
ARG TARGETARCH

# Ubuntu's mirrors are briefly inconsistent while they sync ("File has unexpected
# size"), so the index download is retried rather than failing the build.
RUN n=0; until apt-get -o Acquire::Retries=3 update; do \
      n=$((n+1)); [ "$n" -lt 5 ] || exit 1; rm -rf /var/lib/apt/lists/*; sleep $((n*15)); \
    done \
 && DEBIAN_FRONTEND=noninteractive apt-get upgrade -y \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      ca-certificates curl git tmux ncurses-term sudo openssh-server less xz-utils unzip \
      build-essential pkg-config iproute2 iputils-ping procps \
 && rm -rf /var/lib/apt/lists/* /etc/ssh/ssh_host_*

# Downloads that stall are retried rather than waited on (nodejs.org does, at times).
RUN set -e; fetch() { curl -fsSL --retry 5 --retry-all-errors --speed-limit 50000 --speed-time 20 -o "$3" "$1"; echo "$2  $3" | sha256sum -c --quiet; }; \
    case "$TARGETARCH" in \
      amd64) node=x64 nodesum=e18f625c59096773a08eabc889e41a9b44a265478ca3ad36441b66f8216dde17 \
             uv=x86_64 uvsum=fc144c577172cbfa374cba6d7c5495007e9d176cc8eea57b028797e8cce817d5 ;; \
      arm64) node=arm64 nodesum=1d72b6c0f94bed300f455af7a57c373b1b899cf6768c51176b336a200db5de31 \
             uv=aarch64 uvsum=3dbbf7b37a9d0af4522ac710a56b76217ee99679f4aded4b1ceb6f72ee37d825 ;; \
    esac; \
    fetch https://nodejs.org/dist/v24.24.0/node-v24.24.0-linux-$node.tar.xz $nodesum /tmp/node.tar.xz; \
    tar -xJf /tmp/node.tar.xz -C /usr/local --strip-components=1 --exclude='*/CHANGELOG.md' --exclude='*/README.md'; \
    install -Dm644 /usr/local/LICENSE /usr/local/share/doc/node/LICENSE; rm /usr/local/LICENSE; \
    fetch https://github.com/astral-sh/uv/releases/download/0.13.17/uv-$uv-unknown-linux-musl.tar.gz $uvsum /tmp/uv.tar.gz; \
    tar -xzf /tmp/uv.tar.gz -C /tmp && install -m755 /tmp/uv-$uv-unknown-linux-musl/uv /tmp/uv-$uv-unknown-linux-musl/uvx /usr/local/bin/; \
    rm -rf /tmp/*

# gh, agent-browser with Chrome for Testing, and tuistory: see tools.sh.
# The published image is built with SKIP_CHROME=1: Chrome's terms don't clearly let
# others pass it on, so each machine downloads its own.
ARG SKIP_CHROME
COPY tools.sh /tmp/
RUN sh -e /tmp/tools.sh && rm -rf /tmp/* /root/.npm /var/lib/dbus/machine-id && : >/etc/machine-id
