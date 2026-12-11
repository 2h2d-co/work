FROM debian:13-slim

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
    openssh-client \
    ripgrep \
    fd-find \
    jq \
    build-essential \
    pkg-config \
    file \
    less \
    procps \
    unzip \
    xz-utils \
    zstd \
  && rm -rf /var/lib/apt/lists/* \
  && mkdir -p /dev /home/work /cache /mise/cache

ENV MISE_DATA_DIR=/mise
ENV MISE_CONFIG_DIR=/mise
ENV MISE_CACHE_DIR=/mise/cache
ENV MISE_INSTALL_PATH=/usr/local/bin/mise
ENV MISE_YES=1
ENV HOME=/home/work
ENV XDG_CACHE_HOME=/cache
ENV SHELL=/bin/bash
ENV PATH=/mise/shims:$PATH

RUN curl -fsSL https://mise.run | sh \
  && echo 'eval "$(/usr/local/bin/mise activate bash)"' >> /etc/bash.bashrc

WORKDIR /home/work

CMD ["/bin/bash", "-l"]
