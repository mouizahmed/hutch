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
 && rm -rf /var/lib/apt/lists/*

# Downloads that stall are retried rather than waited on (nodejs.org does, at times).
RUN set -e; fetch() { curl -fsSL --retry 5 --retry-all-errors --speed-limit 50000 --speed-time 20 -o "$3" "$1"; echo "$2  $3" | sha256sum -c --quiet; }; \
    case "$TARGETARCH" in \
      amd64) node=x64 nodesum=6c172a9ab6718f7b801fb5a7bd486af2ee5e32758086a04b84fcce2aa77095e6 \
             uv=x86_64 uvsum=b0828fc4cdc47d65951e94b5f0a15a5364420e8dcd88723f3b21e7a2eb30bbc3 ;; \
      arm64) node=arm64 nodesum=dbabf7a1cbf947e6059ffad2c27b80041db97dea1e553b62afdee7f13fca336e \
             uv=aarch64 uvsum=281ca6cf43f4e26e35474839ad4861be86de42af2682f74134460f5b2071b96d ;; \
    esac; \
    fetch https://nodejs.org/dist/v24.22.1/node-v24.22.1-linux-$node.tar.xz $nodesum /tmp/node.tar.xz; \
    tar -xJf /tmp/node.tar.xz -C /usr/local --strip-components=1 --exclude='*/CHANGELOG.md' --exclude='*/README.md' --exclude='*/LICENSE'; \
    fetch https://github.com/astral-sh/uv/releases/download/0.13.0/uv-$uv-unknown-linux-musl.tar.gz $uvsum /tmp/uv.tar.gz; \
    tar -xzf /tmp/uv.tar.gz -C /tmp && install -m755 /tmp/uv-$uv-unknown-linux-musl/uv /tmp/uv-$uv-unknown-linux-musl/uvx /usr/local/bin/; \
    rm -rf /tmp/*

# gh, agent-browser with Chrome for Testing, and tuistory: see tools.sh.
COPY tools.sh /tmp/
RUN sh -e /tmp/tools.sh && rm -rf /tmp/* /root/.npm
