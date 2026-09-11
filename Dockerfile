ARG GO_IMAGE=hub.i.basemind.com/docker-hub/golang:1.26
ARG APT_MIRROR=https://artifactory.stepfun-inc.com/artifactory
ARG GOMAXPROCS=2

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS tools

ARG TARGETOS
ARG TARGETARCH
ARG GOPROXY
ARG GOPRIVATE
ENV GOPROXY=${GOPROXY:-https://artifactory.stepfun-inc.com/artifactory/api/go/golang-proxy}
ENV GOPRIVATE=${GOPRIVATE:-*.basemind.com}
WORKDIR /workspace
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go install github.com/go-delve/delve/cmd/dlv@v1.23 && \
    find /go -type f -name dlv -exec cp {} /go/bin/dlv \;

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS buildimage

ARG GOPROXY
ARG GOPRIVATE
ARG APT_MIRROR
ARG GOMAXPROCS=1
ARG TARGETOS
ARG TARGETARCH
ARG JUICEFS_REPO_URL=https://github.com/juicedata/juicefs
ARG JUICEFS_REPO_BRANCH=main
ARG JUICEFS_REPO_REF=${JUICEFS_REPO_BRANCH}

ENV GOPROXY=${GOPROXY:-https://artifactory.stepfun-inc.com/artifactory/api/go/golang-proxy}
ENV GOPRIVATE=${GOPRIVATE:-*.basemind.com}
ENV GOMAXPROCS=${GOMAXPROCS}
ENV GOTOOLCHAIN=auto
ENV GODEBUG="asyncpreemptoff=1"
ENV DEBIAN_FRONTEND=noninteractive

WORKDIR /workspace

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
RUN sed -i "s|http://deb\.debian\.org|${APT_MIRROR}|g" /etc/apt/sources.list.d/debian.sources
RUN apt-get update -y --fix-missing
RUN apt-get install -y --no-install-recommends musl musl-tools gcc-aarch64-linux-gnu libc6-dev-arm64-cross
COPY . /workspace
# .dockerignore excludes .git; Makefile supplies those version metadata.
ARG REVISION
ARG REVISIONDATE
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    test -n "${REVISION}" && test -n "${REVISIONDATE}" && \
    if [ "${TARGETARCH}" = "arm64" ]; then \
      CGO_ENABLED=1 CC=aarch64-linux-gnu-gcc GOOS=${TARGETOS} GOARCH=${TARGETARCH} GOMAXPROCS=${GOMAXPROCS:-1} \
        make juicefs REVISION="${REVISION}" REVISIONDATE="${REVISIONDATE}"; \
    else \
      GOMAXPROCS=${GOMAXPROCS:-1} make juicefs STATIC=1 REVISION="${REVISION}" REVISIONDATE="${REVISIONDATE}"; \
    fi
RUN mv juicefs /usr/local/bin/juicefs

# ----------

FROM ${GO_IMAGE}
ARG GOPROXY=https://artifactory.stepfun-inc.com/artifactory/api/go/golang-proxy
ARG GOPRIVATE=*.basemind.com
ARG APT_MIRROR
ENV GOPROXY=${GOPROXY}
ENV GOPRIVATE=${GOPRIVATE}
ENV GOTOOLCHAIN=auto
ENV DEBIAN_FRONTEND=noninteractive

RUN sed -i "s|http://deb\.debian\.org|${APT_MIRROR}|g" /etc/apt/sources.list.d/debian.sources
RUN apt-get update -y --fix-missing
RUN apt-get install -y --no-install-recommends wget fuse3 gnupg2 curl htop vim fio less inetutils-ping tmux tree attr python3-pip bsdmainutils \
    netcat-openbsd net-tools lsof sysstat iotop iperf file iftop ethtool nethogs dstat tcpdump atop
RUN pip install py-spy --break-system-packages -i http://mirrors.i.basemind.com/pypi/simple/ --trusted-host mirrors.i.basemind.com

COPY --from=tools /go/bin/dlv /usr/local/bin/dlv
COPY --from=buildimage /usr/local/bin/juicefs /usr/local/bin/juicefs
WORKDIR /jfs
RUN ln -s /usr/local/bin/juicefs /bin/mount.juicefs && /usr/local/bin/juicefs --version
