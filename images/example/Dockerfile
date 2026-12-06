# An example runner image to start your own from. It is a cut-down version of
# the image runner-warden's own CI uses (images/runner/Dockerfile).
#
# Use it one of two ways:
#   - let runner-warden build it: copy this file to the host, edit it, and set
#       [linux]
#       dockerfile = "/etc/runner-warden/<instance>/Dockerfile"
#     (`runner-warden setup` offers to do both). An edit is picked up at the
#     next restart: the image is rebuilt because its tag follows the file.
#   - build and push it yourself, then set  image = "ghcr.io/my-org/my-runner:1"
#     and, for a private image, run `runner-warden registry login ghcr.io`.
#
# The one rule for a runner image: GitHub's runner must be in /home/runner,
# owned by a user called "runner". Starting FROM GitHub's image gives you that.
# To start from plain Debian or Ubuntu, set  base = "ubuntu:24.04"  in the
# config and runner-warden adds the runner for you.

# GitHub's own runner image: Ubuntu, the runner, git and the docker CLI.
# Pin a version tag in place of "latest" for builds you can repeat.
FROM ghcr.io/actions/actions-runner:latest

# Installing needs root; the last line hands back to the runner user.
USER root

# Docker sets this to amd64 or arm64, so one file builds for both.
ARG TARGETARCH

RUN set -eux; \
    # 1. Tools from the distribution: add the packages your workflows call.
    apt-get update; \
    apt-get install -y --no-install-recommends \
      build-essential ca-certificates make rsync wget zip zstd; \
    \
    # 2. A tool from its vendor's apt repository (here the GitHub CLI): add
    #    the signing key and the source, then install as usual.
    install -d -m 0755 /etc/apt/keyrings; \
    wget -qO /etc/apt/keyrings/githubcli.gpg https://cli.github.com/packages/githubcli-archive-keyring.gpg; \
    echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/githubcli.gpg] https://cli.github.com/packages stable main" \
      > /etc/apt/sources.list.d/github-cli.list; \
    apt-get update; \
    apt-get install -y --no-install-recommends gh; \
    \
    # 3. A tool shipped as one binary (here docker compose): download it for
    #    this architecture. Pin a version in the URL for repeatable builds.
    arch="${TARGETARCH:-$(dpkg --print-architecture)}"; \
    case "$arch" in amd64) carch=x86_64 ;; arm64) carch=aarch64 ;; *) echo "unsupported $arch"; exit 1 ;; esac; \
    install -d /usr/local/lib/docker/cli-plugins; \
    wget -qO /usr/local/lib/docker/cli-plugins/docker-compose \
      "https://github.com/docker/compose/releases/latest/download/docker-compose-linux-${carch}"; \
    chmod 0755 /usr/local/lib/docker/cli-plugins/docker-compose; \
    \
    # Keep the image small, and fail the build now if a tool is broken.
    rm -rf /var/lib/apt/lists/*; \
    gh --version; docker compose version

# Jobs run as this user. Leave it last.
USER runner
