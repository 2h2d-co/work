FROM debian:13-slim

ARG MISE_VERSION=2026.12.20
ARG TARGETARCH

SHELL ["/bin/bash", "-o", "pipefail", "-c"]

ENV DEBIAN_FRONTEND=noninteractive
ENV LANG=C.UTF-8
ENV LC_ALL=C.UTF-8

RUN apt-get update \
  && apt-get install -y --no-install-recommends \
    bash \
    zsh \
    ca-certificates \
    curl \
    git \
    git-lfs \
    gnupg \
    openssh-client \
    ripgrep \
    fd-find \
    jq \
    build-essential \
    pkg-config \
    file \
    less \
    procps \
    python3 \
    tar \
    unzip \
    xz-utils \
    zstd \
    libssl-dev \
    libffi-dev \
    zlib1g-dev \
    sqlite3 \
    libsqlite3-dev \
  && rm -rf /var/lib/apt/lists/* \
  && if ! getent group 1000 >/dev/null; then groupadd -g 1000 work; fi \
  && if ! getent passwd 1000 >/dev/null; then useradd -u 1000 -g 1000 -d /home/work -s /bin/bash -M work; fi \
  && mkdir -p /dev /home/work /cache/mise /cache/pnpm/store /cache/uv /cache/npm /cache/go/pkg/mod /cache/go/build /mise/cache /mise/installs /mise/shims /mise/downloads /mise/state \
  && chown -R 1000:1000 /cache /home/work

RUN arch="${TARGETARCH:-$(dpkg --print-architecture)}" \
  && case "${arch}" in \
    amd64) mise_arch="x64" ;; \
    arm64) mise_arch="arm64" ;; \
    *) echo "unsupported arch: ${arch}" >&2; exit 1 ;; \
  esac \
  && tarball="mise-v${MISE_VERSION}-linux-${mise_arch}.tar.xz" \
  && base_url="https://github.com/jdx/mise/releases/download/v${MISE_VERSION}" \
  && tmpdir="$(mktemp -d)" \
  && curl -fsSL "${base_url}/${tarball}" -o "${tmpdir}/${tarball}" \
  && curl -fsSL "${base_url}/SHASUMS256.txt" -o "${tmpdir}/SHASUMS256.txt" \
  && (cd "${tmpdir}" && sha256sum -c --ignore-missing SHASUMS256.txt) \
  && tar -xJf "${tmpdir}/${tarball}" -C "${tmpdir}" \
  && install -m 0755 "${tmpdir}/mise/bin/mise" /usr/local/bin/mise \
  && rm -rf "${tmpdir}" \
  && printf 'export MISE_SYSTEM_DATA_DIR="${MISE_SYSTEM_DATA_DIR:-/mise}"\nexport MISE_DATA_DIR="${MISE_DATA_DIR:-/home/work/.local/share/mise}"\nexport PATH="${MISE_DATA_DIR}/shims:${MISE_SYSTEM_DATA_DIR}/shims:$PATH"\n' > /etc/profile.d/mise.sh \
  && chmod 0644 /etc/profile.d/mise.sh \
  && printf 'export MISE_SYSTEM_DATA_DIR="${MISE_SYSTEM_DATA_DIR:-/mise}"\nexport MISE_DATA_DIR="${MISE_DATA_DIR:-/home/work/.local/share/mise}"\nexport PATH="${MISE_DATA_DIR}/shims:${MISE_SYSTEM_DATA_DIR}/shims:$PATH"\neval "$(/usr/local/bin/mise activate bash)"\n' >> /etc/bash.bashrc \
  && if [ -d /etc/zsh ]; then \
    printf 'export MISE_SYSTEM_DATA_DIR="${MISE_SYSTEM_DATA_DIR:-/mise}"\nexport MISE_DATA_DIR="${MISE_DATA_DIR:-/home/work/.local/share/mise}"\nexport PATH="${MISE_DATA_DIR}/shims:${MISE_SYSTEM_DATA_DIR}/shims:$PATH"\n' >> /etc/zsh/zshenv; \
    printf 'eval "$(/usr/local/bin/mise activate zsh)"\n' >> /etc/zsh/zshrc; \
  fi

ENV MISE_SYSTEM_DATA_DIR=/mise
ENV MISE_DATA_DIR=/home/work/.local/share/mise
ENV MISE_CONFIG_DIR=/mise
ENV MISE_GLOBAL_CONFIG_FILE=/mise/config.toml
ENV MISE_CACHE_DIR=/cache/mise
ENV MISE_INSTALL_PATH=/usr/local/bin/mise
ENV MISE_YES=1
ENV HOME=/home/work
ENV XDG_CACHE_HOME=/cache
ENV SHELL=/bin/bash
ENV PATH=/home/work/.local/share/mise/shims:/mise/shims:/usr/local/bin:/usr/bin:/bin

COPY mise-context/ /tmp/mise-context/

RUN --mount=type=secret,id=github_token \
    --mount=type=cache,target=/mise/cache \
    --mount=type=cache,target=/root/.cache/uv \
    --mount=type=cache,target=/root/.npm \
  if [ -s /tmp/mise-context/config.toml ]; then \
    cp /tmp/mise-context/config.toml /mise/config.toml; \
    if [ -s /tmp/mise-context/mise.lock ]; then \
      cp /tmp/mise-context/mise.lock /mise/mise.lock; \
    fi; \
    if [ -d /tmp/mise-context/locks ]; then \
      cp -R /tmp/mise-context/locks /mise/locks; \
    fi; \
    if [ -f /run/secrets/github_token ]; then \
      export GITHUB_TOKEN="$(cat /run/secrets/github_token)"; \
    fi; \
    unset MISE_SYSTEM_DATA_DIR; \
    export MISE_DATA_DIR=/mise; \
    /usr/local/bin/mise trust /mise/config.toml \
    && /usr/local/bin/mise install --yes \
    && /usr/local/bin/mise reshim; \
  fi \
  && rm -rf /tmp/mise-context \
  && if [ -f /mise/config.toml ]; then chmod 0644 /mise/config.toml; fi \
  && if [ -f /mise/mise.lock ]; then chmod 0644 /mise/mise.lock; fi \
  && if [ -d /mise/locks ]; then chmod -R a+rX /mise/locks; fi \
  && chmod -R a+rX /mise \
  && chown -R 1000:1000 /cache /home/work \
  && chmod -R a+rwX /cache /home/work

WORKDIR /home/work

USER 1000:1000

CMD ["/bin/bash", "-l"]
