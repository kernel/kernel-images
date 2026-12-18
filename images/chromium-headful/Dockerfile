FROM docker.io/golang:1.27.3 AS server-builder
WORKDIR /workspace/server

# Allow cross-compilation when building with BuildKit platforms
ARG TARGETARCH
ARG TARGETOS
ARG CACHEIDPREFIX=${TARGETOS:-linux}-${TARGETARCH:-amd64}-golang12610
ENV CGO_ENABLED=0

COPY server/go.mod ./
COPY server/go.sum ./
RUN --mount=type=cache,target=/root/.cache/go-build,id=$CACHEIDPREFIX-go-build \
    --mount=type=cache,target=/go/pkg/mod,id=$CACHEIDPREFIX-go-pkg-mod \
    go mod download

COPY server/ .

# Build kernel-images API
RUN --mount=type=cache,target=/root/.cache/go-build,id=$CACHEIDPREFIX-go-build \
    --mount=type=cache,target=/go/pkg/mod,id=$CACHEIDPREFIX-go-pkg-mod \
    GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} \
    go build -ldflags="-s -w" -o /out/kernel-images-api ./cmd/api

# Build chromium launcher
RUN --mount=type=cache,target=/root/.cache/go-build,id=$CACHEIDPREFIX-go-build \
    --mount=type=cache,target=/go/pkg/mod,id=$CACHEIDPREFIX-go-pkg-mod \
    GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} \
    go build -ldflags="-s -w" -o /out/chromium-launcher ./cmd/chromium-launcher

# Build container entrypoint wrapper (replaces wrapper.sh)
RUN --mount=type=cache,target=/root/.cache/go-build,id=$CACHEIDPREFIX-go-build \
    --mount=type=cache,target=/go/pkg/mod,id=$CACHEIDPREFIX-go-pkg-mod \
    GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} \
    go build -ldflags="-s -w" -o /out/wrapper ./cmd/wrapper

# Build supervisord eventlistener shim
RUN --mount=type=cache,target=/root/.cache/go-build,id=$CACHEIDPREFIX-go-build \
    --mount=type=cache,target=/go/pkg/mod,id=$CACHEIDPREFIX-go-pkg-mod \
    GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} \
    go build -ldflags="-s -w" -o /out/kernel-images-supervisord-shim ./cmd/supervisord-shim

# Build camera passthrough daemon (lib/camera)
RUN --mount=type=cache,target=/root/.cache/go-build,id=$CACHEIDPREFIX-go-build \
    --mount=type=cache,target=/go/pkg/mod,id=$CACHEIDPREFIX-go-pkg-mod \
    GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} \
    go build -ldflags="-s -w" -o /out/camerad ./cmd/camerad

# webrtc client
FROM node:22-bullseye-slim AS client
WORKDIR /src

# Allow cross-compilation when building with BuildKit platforms
ARG TARGETARCH
ARG TARGETOS
ARG CACHEIDPREFIX=${TARGETOS:-linux}-${TARGETARCH:-amd64}-node22bullseye

COPY images/chromium-headful/client/package*.json ./
RUN --mount=type=cache,target=/root/.npm,id=$CACHEIDPREFIX-npm npm install
COPY images/chromium-headful/client/ .
RUN --mount=type=cache,target=/root/.npm,id=$CACHEIDPREFIX-npm npm run build

# xorg dependencies
FROM docker.io/ubuntu:22.04 AS xorg-deps
WORKDIR /xorg

# Allow cross-compilation when building with BuildKit platforms
ARG TARGETARCH
ARG TARGETOS
ARG CACHEIDPREFIX=${TARGETOS:-linux}-${TARGETARCH:-amd64}-ubuntu2204

ENV DEBIAN_FRONTEND=noninteractive
RUN --mount=type=cache,target=/var/cache/apt,sharing=locked,id=$CACHEIDPREFIX-apt-cache \
    --mount=type=cache,target=/var/lib/apt,sharing=locked,id=$CACHEIDPREFIX-apt-lib \
    set -eux; \
    rm -f /etc/apt/apt.conf.d/docker-clean; \
    echo 'Binary::apt::APT::Keep-Downloaded-Packages "true";' > /etc/apt/apt.conf.d/keep-cache; \
    apt-get update; \
    apt-get --no-install-recommends -y install \
    git gcc pkgconf autoconf automake libtool make xorg-dev xutils-dev;
COPY images/chromium-headful/xorg-deps/ /xorg/
# build xf86-video-dummy v0.3.8 with RandR support
RUN --mount=type=cache,target=/var/cache/apt,sharing=locked,id=$CACHEIDPREFIX-apt-cache \
    --mount=type=cache,target=/var/lib/apt,sharing=locked,id=$CACHEIDPREFIX-apt-lib \
    set -eux; \
    cd xf86-video-dummy/v0.3.8; \
    patch -p1 < ../01_v0.3.8_xdummy-randr.patch; \
    autoreconf -v --install; \
    ./configure; \
    make -j$(nproc); \
    make install;
# build custom input driver
RUN --mount=type=cache,target=/var/cache/apt,sharing=locked,id=$CACHEIDPREFIX-apt-cache \
    --mount=type=cache,target=/var/lib/apt,sharing=locked,id=$CACHEIDPREFIX-apt-lib \
    set -eux; \
    cd xf86-input-neko; \
    ./autogen.sh --prefix=/usr; \
    ./configure; \
    make -j$(nproc); \
    make install;

# camera kernel modules: V4L2 core + the camera-persona v4l2loopback, built
# against the hypeman guest kernel they will load into (guests load unsigned
# modules). CAMERA_KERNEL_TAG must match hypeman's DefaultKernelVersion — if
# it drifts, camerad's finit_module fails at session start (camera unusable,
# live view unaffected), which is the signal to bump it.
FROM docker.io/debian:bookworm-slim AS camera-modules
ARG TARGETARCH
ARG CAMERA_KERNEL_TAG=ch-6.12.8-kernel-3.3-202611131
RUN apt-get update -qq \
    && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends \
    build-essential bc bison flex libssl-dev libelf-dev git curl ca-certificates \
    kmod cpio python3 pahole dwarves \
    && rm -rf /var/lib/apt/lists/*
COPY images/chromium-headful/camera/ /src/
RUN if [ "${TARGETARCH:-amd64}" = "amd64" ]; then \
    /src/build-modules.sh "$CAMERA_KERNEL_TAG" /out; \
    else \
    echo "camera passthrough modules are currently amd64-only"; \
    mkdir -p /out; \
    fi

FROM docker.io/ubuntu:22.04 AS ffmpeg-downloader

# Allow cross-compilation when building with BuildKit platforms
ARG TARGETARCH
ARG TARGETOS
ARG CACHEIDPREFIX=${TARGETOS:-linux}-${TARGETARCH:-amd64}-ubuntu2204

RUN --mount=type=cache,target=/var/cache/apt,sharing=locked,id=$CACHEIDPREFIX-apt-cache \
    --mount=type=cache,target=/var/lib/apt,sharing=locked,id=$CACHEIDPREFIX-apt-lib \
    set -xe; \
    rm -f /etc/apt/apt.conf.d/docker-clean; \
    echo 'Binary::apt::APT::Keep-Downloaded-Packages "true";' > /etc/apt/apt.conf.d/keep-cache; \
    apt-get -yqq update; \
    apt-get -yqq --no-install-recommends install ca-certificates curl xz-utils; \
    dpkg --compare-versions "$(dpkg-query -W -f='${Version}' ca-certificates)" ge 20260816ubuntu0.22.04.1;

# Download a pinned FFmpeg static build for the recording server
RUN --mount=type=cache,target=/tmp/cache/ffmpeg,sharing=locked,id=$CACHEIDPREFIX-ffmpeg \
    <<-'EOT'
    set -eux
    FFMPEG_CACHE_PATH="/tmp/cache/ffmpeg"
    FFMPEG_RELEASE="autobuild-2026-07-31-14-10"
    FFMPEG_VERSION="n7.1.5-12-g1fdbca85aa"
    case ${TARGETARCH:-amd64} in
        "amd64") FFMPEG_TARGET_ARCH="64" ;;
        "arm64") FFMPEG_TARGET_ARCH="arm64" ;;
    esac
    FFMPEG_TARGET=linux${FFMPEG_TARGET_ARCH:?}
    ARCHIVE_NAME="ffmpeg-${FFMPEG_VERSION}-${FFMPEG_TARGET}-gpl-7.1.tar.xz"
    FFMPEG_CACHED_ARCHIVE_PATH="$FFMPEG_CACHE_PATH/$ARCHIVE_NAME"
    FFMPEG_CACHED_ARCHIVE_CHECKSUM_PATH="$FFMPEG_CACHED_ARCHIVE_PATH.sha256"
    RELEASE_URL="https://github.com/BtbN/FFmpeg-Builds/releases/download/$FFMPEG_RELEASE"
    URL="$RELEASE_URL/$ARCHIVE_NAME"
    TEMPORARY_SHA256_CHECKSUM_PATH=$(mktemp /tmp/tmp_sha256.XXXXXXXXXX)
    CONTINUE="true"
    echo "Downloading FFmpeg checksum"
    if curl --connect-timeout 10 -fsSL "$RELEASE_URL/checksums.sha256" -o $TEMPORARY_SHA256_CHECKSUM_PATH; then
        grep -F "$ARCHIVE_NAME" $TEMPORARY_SHA256_CHECKSUM_PATH > $FFMPEG_CACHED_ARCHIVE_CHECKSUM_PATH
    else
        echo "Failed to connect to ffmpeg static build provider for checksum."
        echo "Checking for cached version to use."
        if [ -f "$FFMPEG_CACHED_ARCHIVE_CHECKSUM_PATH" ]; then
            echo "Found cached checksum."
        else
            echo "Unable to locate cached checksum."
            CONTINUE="false"
        fi
    fi
    rm $TEMPORARY_SHA256_CHECKSUM_PATH

    if [ "$CONTINUE" = "false" ]; then
        exit 1
    fi

    echo "Checking cache for FFmpeg archive and validating checksum"
    if (cd $FFMPEG_CACHE_PATH && sha256sum --check $FFMPEG_CACHED_ARCHIVE_CHECKSUM_PATH); then
        echo "Checksum validated, using cached FFmpeg archive"
    else
        echo "Downloading FFmpeg static build from $URL"
        curl -fsSL "$URL" -o $FFMPEG_CACHED_ARCHIVE_PATH
        echo "Validating checksum of FFmpeg static build download"
        (cd $FFMPEG_CACHE_PATH && sha256sum --check $FFMPEG_CACHED_ARCHIVE_CHECKSUM_PATH)
    fi

    tar -xJf $FFMPEG_CACHED_ARCHIVE_PATH -C /tmp
    install -m755 /tmp/ffmpeg-*/bin/ffmpeg  /usr/local/bin/ffmpeg
    install -m755 /tmp/ffmpeg-*/bin/ffprobe /usr/local/bin/ffprobe
    rm -rf /tmp/ffmpeg*
EOT

FROM ghcr.io/kernel/neko/base:3.0.8-v1.6.6 AS neko
FROM node:22-bullseye-slim AS node-22
FROM docker.io/library/docker:29.8.2-dind AS docker
ARG TARGETARCH
COPY shared/docker/update-containerd.sh /tmp/update-containerd.sh
RUN sh /tmp/update-containerd.sh "${TARGETARCH:-amd64}" && rm /tmp/update-containerd.sh
FROM docker.io/ubuntu:22.04

# Allow cross-compilation when building with BuildKit platforms
ARG TARGETARCH
ARG TARGETOS
ARG CACHEIDPREFIX=${TARGETOS:-linux}-${TARGETARCH:-amd64}-ubuntu2204

ENV DEBIAN_FRONTEND=noninteractive
ENV DEBIAN_PRIORITY=high

RUN --mount=type=cache,target=/var/cache/apt,sharing=locked,id=$CACHEIDPREFIX-apt-cache \
    --mount=type=cache,target=/var/lib/apt,sharing=locked,id=$CACHEIDPREFIX-apt-lib \
    rm -f /etc/apt/apt.conf.d/docker-clean; \
    echo 'Binary::apt::APT::Keep-Downloaded-Packages "true";' > /etc/apt/apt.conf.d/keep-cache; \
    apt-get update && \
    apt-get -y upgrade && \
    apt-get --no-install-recommends -y install  \
    gpg \
    # UI Requirements
    xvfb \
    xterm \
    xdotool \
    scrot \
    imagemagick \
    sudo \
    openbox \
    curl \
    # Network tools
    net-tools \
    netcat \
    # Userland apps
    x11-apps \
    # xprop, used to detect when the window manager has taken the display
    x11-utils \
    # not started by the image: kept for workloads that start a tint2 panel
    # through the process API
    tint2 \
    wget \
    xdg-utils \
    libvulkan1 \
    fontconfig \
    locales \
    tzdata \
    unzip && \
    locale-gen en_US.UTF-8 en_GB.UTF-8 en_CA.UTF-8 en_IE.UTF-8 en_SG.UTF-8 && \
    apt-get clean && rm -rf /var/lib/apt/lists/*

# Install fonts to match a realistic Ubuntu 22.04 desktop fingerprint.
# A minimal container has only 3 fonts, which is a strong fingerprinting signal
# used by reCAPTCHA Enterprise and other bot detection vendors.
RUN apt-get update && \
    apt-get --no-install-recommends -y install \
    fonts-liberation \
    fonts-liberation2 \
    fonts-noto-cjk \
    fonts-noto-color-emoji \
    fonts-noto-core \
    fonts-noto-mono \
    fonts-nanum \
    fonts-dejavu-core \
    fonts-dejavu-extra \
    fonts-freefont-ttf \
    fonts-ubuntu \
    fonts-opensymbol \
    fonts-roboto \
    fonts-smc-chilanka \
    fonts-hosny-amiri \
    fonts-indic \
    fonts-kacst \
    fonts-kacst-one \
    fonts-khmeros-core \
    fonts-lao \
    fonts-lklug-sinhala \
    fonts-sil-abyssinica \
    fonts-sil-padauk \
    fonts-thai-tlwg \
    fonts-tibetan-machine \
    fonts-sarai \
    fonts-urw-base35 \
    fonts-crosextra-carlito \
    fonts-crosextra-caladea \
    fonts-lato \
    fonts-font-awesome && \
    fc-cache -f && \
    apt-get clean && rm -rf /var/lib/apt/lists/*

# install ffmpeg manually since the version available in apt is from the 4.x branch due to #drama.
COPY --from=ffmpeg-downloader /usr/local/bin/ffmpeg /usr/local/bin/ffmpeg
COPY --from=ffmpeg-downloader /usr/local/bin/ffprobe /usr/local/bin/ffprobe

# third-party notices and license texts, readable in the running image
COPY shared/legal/THIRD-PARTY-NOTICES.txt /usr/share/doc/kernel/THIRD-PARTY-NOTICES.txt

# runtime
ENV USERNAME=root
RUN --mount=type=cache,target=/var/cache/apt,sharing=locked,id=$CACHEIDPREFIX-apt-cache \
    --mount=type=cache,target=/var/lib/apt,sharing=locked,id=$CACHEIDPREFIX-apt-lib \
    set -eux; \
    apt-get update; \
    apt-get --no-install-recommends -y install \
    wget ca-certificates supervisor xclip xdotool unclutter \
    pulseaudio dbus-x11 xserver-xorg-video-dummy \
    libcairo2 libxcb1 libxrandr2 libxv1 libopus0 libvpx7 \
    x11-xserver-utils \
    gstreamer1.0-plugins-base gstreamer1.0-plugins-good \
    gstreamer1.0-plugins-bad gstreamer1.0-plugins-ugly \
    gstreamer1.0-pulseaudio gstreamer1.0-omx; \
    dpkg --compare-versions "$(dpkg-query -W -f='${Version}' ca-certificates)" ge 20260816ubuntu0.22.04.1; \
    #
    # install libxcvt0 (not available in debian:bullseye)
    ARCH=$(dpkg --print-architecture); \
    wget http://ftp.de.debian.org/debian/pool/main/libx/libxcvt/libxcvt0_0.1.2-1_${ARCH}.deb; \
    apt-get --no-install-recommends install ./libxcvt0_0.1.2-1_${ARCH}.deb; \
    rm ./libxcvt0_0.1.2-1_${ARCH}.deb; \
    #
    # workaround for an X11 problem: http://blog.tigerteufel.de/?p=476
    mkdir /tmp/.X11-unix; \
    chmod 1777 /tmp/.X11-unix; \
    chown $USERNAME /tmp/.X11-unix/; \
    #
    # make directories for neko
    mkdir -p /etc/neko /var/www /var/log/neko \
    /tmp/runtime-$USERNAME \
    /home/$USERNAME/.config/pulse  \
    /home/$USERNAME/.local/share/xorg; \
    chmod 1777 /var/log/neko; \
    chown $USERNAME /var/log/neko/ /tmp/runtime-$USERNAME; \
    chown -R $USERNAME:$USERNAME /home/$USERNAME;

# sqlite3 for debugging the cookies file; runtime libs are chrome-for-testing's listed deb.deps.
RUN --mount=type=cache,target=/var/cache/apt,sharing=locked,id=$CACHEIDPREFIX-apt-cache \
    --mount=type=cache,target=/var/lib/apt,sharing=locked,id=$CACHEIDPREFIX-apt-lib \
    apt-get update -y && \
    apt-get --no-install-recommends -y install \
        sqlite3 \
        libasound2 libatk-bridge2.0-0 libatk1.0-0 libatspi2.0-0 \
        libcups2 libdbus-1-3 libdrm2 libgbm1 libglib2.0-0 libgtk-3-0 \
        libnspr4 libnss3 libpango-1.0-0 libxcomposite1 libxdamage1 \
        libxext6 libxfixes3 libxkbcommon0;

# Install Chrome + ChromeDriver as a matched pair from chrome-for-testing so they cannot drift apart.
# Regional pack filenames preserve each locale identifier while reusing en-GB UI strings.
ARG CHROME_VERSION=155.0.8059.84
RUN set -eux; \
    case "${TARGETARCH:-amd64}" in \
        amd64) CFT_PLATFORM="linux64" ;; \
        arm64) CFT_PLATFORM="linux-arm64" ;; \
        *) echo "Unsupported architecture: ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    curl -fsSL "https://storage.googleapis.com/chrome-for-testing-public/${CHROME_VERSION}/${CFT_PLATFORM}/chrome-${CFT_PLATFORM}.zip" -o /tmp/chrome.zip; \
    curl -fsSL "https://storage.googleapis.com/chrome-for-testing-public/${CHROME_VERSION}/${CFT_PLATFORM}/chromedriver-${CFT_PLATFORM}.zip" -o /tmp/cd.zip; \
    unzip -q /tmp/chrome.zip -d /opt; \
    unzip -q /tmp/cd.zip -d /tmp; \
    mv "/opt/chrome-${CFT_PLATFORM}" /opt/chrome-for-testing; \
    mv /opt/chrome-for-testing/chrome /opt/chrome-for-testing/chromium; \
    for locale in en-CA en-IE en-SG; do cp /opt/chrome-for-testing/locales/en-GB.pak "/opt/chrome-for-testing/locales/${locale}.pak"; done; \
    ln -sf /opt/chrome-for-testing/chromium /usr/bin/chromium; \
    mv "/tmp/chromedriver-${CFT_PLATFORM}/chromedriver" /usr/local/bin/chromedriver; \
    chmod +x /usr/local/bin/chromedriver /opt/chrome-for-testing/chromium; \
    rm -rf /tmp/chrome.zip /tmp/cd.zip "/tmp/chromedriver-${CFT_PLATFORM}"

# Chrome for Testing reads managed policies from /etc/opt/chrome_for_testing/policies, but
# the server writes them to /etc/chromium/policies. Symlink so writes flow to the real path.
RUN mkdir -p /etc/chromium/policies/managed /etc/opt/chrome_for_testing && \
    ln -sfn /etc/chromium/policies /etc/opt/chrome_for_testing/policies
COPY shared/chromium-policies/managed/policy.json /etc/chromium/policies/managed/policy.json

# install Node.js 22.x by copying from the node:22-bullseye-slim stage
COPY --from=node-22 /usr/local/bin/node /usr/local/bin/node
COPY --from=node-22 /usr/local/lib/node_modules /usr/local/lib/node_modules
# Add system CAs without replacing Node's bundled trust roots.
ENV NODE_EXTRA_CA_CERTS=/etc/ssl/certs/ca-certificates.crt
# Recreate symlinks for npm/npx/corepack to point into node_modules
RUN set -eux; \
    ln -sf /usr/local/lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm; \
    ln -sf /usr/local/lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx; \
    if [ -e /usr/local/lib/node_modules/corepack/dist/corepack.js ]; then \
    ln -sf /usr/local/lib/node_modules/corepack/dist/corepack.js /usr/local/bin/corepack; \
    fi

# Install TypeScript, Playwright, Patchright, esbuild globally.
# The playwright daemon is bundled with the engine marked external, so it
# resolves patchright/playwright-core from this global install at runtime, and
# user code in an execute call resolves @playwright/test the same way. Read
# the versions from server/runtime/package.json — the same pins the Browser
# REPL bundles — so both engines in the image agree and neither moves on a
# rebuild without a lockfile change. @playwright/test releases in lockstep
# with playwright-core, so it takes the playwright-core pin.
COPY server/runtime/package.json /tmp/runtime-package.json
RUN --mount=type=cache,target=/root/.npm,id=$CACHEIDPREFIX-npm set -eux; \
    patchright_version="$(node -p "require('/tmp/runtime-package.json').dependencies.patchright")"; \
    playwright_core_version="$(node -p "require('/tmp/runtime-package.json').dependencies['playwright-core']")"; \
    npm install -g typescript esbuild \
        "patchright@${patchright_version}" \
        "playwright-core@${playwright_core_version}" \
        "@playwright/test@${playwright_core_version}"; \
    rm -f /tmp/runtime-package.json

# Pre-install openssh-server and websocat for faster SSH setup via kernel CLI.
# Only installed, NOT configured: no host keys, no custom config, service not enabled.
RUN apt-get update && \
    apt-get --no-install-recommends -y install openssh-server && \
    rm -rf /var/lib/apt/lists/* && \
    rm -f /etc/ssh/ssh_host_* && \
    ARCH=$(dpkg --print-architecture) && \
    case "$ARCH" in \
        amd64) WEBSOCAT_ARCH="x86_64" ;; \
        arm64) WEBSOCAT_ARCH="aarch64" ;; \
        *) echo "Unsupported architecture: $ARCH" && exit 1 ;; \
    esac && \
    curl -fsSL "https://github.com/vi/websocat/releases/download/v1.14.1/websocat.${WEBSOCAT_ARCH}-unknown-linux-musl" \
        -o /usr/local/bin/websocat && \
    chmod +x /usr/local/bin/websocat

# Install Docker tooling without starting the daemon.
COPY --from=docker \
    /usr/local/bin/containerd \
    /usr/local/bin/containerd-shim-runc-v2 \
    /usr/local/bin/docker \
    /usr/local/bin/docker-init \
    /usr/local/bin/docker-proxy \
    /usr/local/bin/dockerd \
    /usr/local/bin/runc \
    /usr/local/bin/
COPY shared/docker/daemon.json /etc/docker/daemon.json
COPY shared/docker/install-docker-dependencies.sh /tmp/install-docker-dependencies.sh
RUN /tmp/install-docker-dependencies.sh && rm /tmp/install-docker-dependencies.sh && \
    dockerd --validate --config-file=/etc/docker/daemon.json

# setup desktop env & app
ENV DISPLAY_NUM=1
ENV HEIGHT=1080
ENV WIDTH=1920
ENV WITHDOCKER=true

COPY images/chromium-headful/xorg.conf /etc/neko/xorg.conf
COPY images/chromium-headful/neko.yaml /etc/neko/neko.yaml
COPY images/chromium-headful/camera-placeholder.png /etc/kernel/camera-placeholder.png
COPY images/chromium-headful/99-kernel-keyboard.gschema.override /usr/share/glib-2.0/schemas/
RUN /usr/lib/*/glib-2.0/glib-compile-schemas --strict /usr/share/glib-2.0/schemas
COPY images/chromium-headful/setxkbmap /usr/local/bin/setxkbmap
RUN chmod +x /usr/local/bin/setxkbmap
COPY --from=neko /usr/bin/neko /usr/bin/neko
COPY --from=client /src/dist/ /var/www
COPY --from=xorg-deps /usr/local/lib/xorg/modules/drivers/dummy_drv.so /usr/lib/xorg/modules/drivers/dummy_drv.so
COPY --from=xorg-deps /usr/local/lib/xorg/modules/input/neko_drv.so /usr/lib/xorg/modules/input/neko_drv.so

COPY shared/start-pulseaudio.sh /usr/local/bin/start-pulseaudio.sh
COPY shared/pulseaudio-daemon.conf /etc/pulse/daemon.conf.d/10-kernel-sample-rate.conf
RUN chmod +x /usr/local/bin/start-pulseaudio.sh
COPY images/chromium-headful/supervisord.conf /etc/supervisor/supervisord.conf
COPY images/chromium-headful/supervisor/services/ /etc/supervisor/conf.d/services/
# Openbox reads /etc/xdg/openbox/rc.xml when the running user has no
# ~/.config/openbox, which keeps this working whether the WM runs as root or
# as the kernel user.
COPY images/chromium-headful/openbox/rc.xml /etc/xdg/openbox/rc.xml
COPY images/chromium-headful/openbox/themes/kernel-light /usr/share/themes/kernel-light
COPY shared/set-desktop-background.sh /usr/local/bin/set-desktop-background.sh
COPY shared/envoy/supervisor-envoy.conf /etc/supervisor/conf.d/services/envoy.conf

# Install Envoy proxy
COPY shared/envoy/install-proxy.sh /usr/local/bin/install-proxy.sh
RUN chmod +x /usr/local/bin/install-proxy.sh && /usr/local/bin/install-proxy.sh && rm /usr/local/bin/install-proxy.sh

# Copy Envoy configuration files
COPY shared/envoy/bootstrap.yaml /etc/envoy/templates/bootstrap.yaml
COPY shared/envoy/init-envoy.sh /usr/local/bin/init-envoy.sh
RUN chmod +x /usr/local/bin/init-envoy.sh

# copy the kernel-images API binary built in the builder stage
COPY --from=server-builder /out/kernel-images-api /usr/local/bin/kernel-images-api
COPY --from=server-builder /out/chromium-launcher /usr/local/bin/chromium-launcher
COPY --from=server-builder /out/kernel-images-supervisord-shim /usr/local/bin/kernel-images-supervisord-shim
COPY --from=server-builder /out/camerad /usr/local/bin/camerad
COPY --from=camera-modules /out/ /usr/lib/kernel-camera/
COPY --from=server-builder /out/wrapper /wrapper

# Copy and compile the Playwright daemon
COPY server/runtime/playwright-daemon.ts server/runtime/page-target-id-cache.ts server/runtime/webmcp.ts /tmp/
RUN esbuild /tmp/playwright-daemon.ts \
    --bundle \
    --platform=node \
    --target=node22 \
    --format=esm \
    --outfile=/usr/local/lib/playwright-daemon.js \
    --external:playwright-core \
    --external:patchright \
    --external:esbuild \
    && rm /tmp/playwright-daemon.ts /tmp/page-target-id-cache.ts /tmp/webmcp.ts

# Copy and install the browser REPL's pinned runtime dependencies before bundling.
COPY server/runtime/ /tmp/browser-repl/
RUN npm ci --ignore-scripts --no-audit --no-fund --omit=dev --prefix /tmp/browser-repl \
    && mkdir -p /usr/local/lib/browser-repl \
    && cp -a /tmp/browser-repl/node_modules /usr/local/lib/browser-repl/node_modules \
    && esbuild /tmp/browser-repl/browser-repl.ts \
      --bundle \
      --platform=node \
      --target=node22 \
      --format=cjs \
      --supported:dynamic-import=true \
      --external:sharp \
      --outfile=/usr/local/lib/browser-repl/browser-repl.js \
    && rm -rf /tmp/browser-repl

RUN useradd -m -s /bin/bash kernel

# Bake the envoy forward-proxy CA cert into the image (system trust store +
# NSS DB for both root and kernel users). See bake-certs.sh for the security
# rationale on sharing the cert across containers built from this image.
COPY shared/envoy/bake-certs.sh /usr/local/bin/bake-certs.sh
RUN chmod +x /usr/local/bin/bake-certs.sh && /usr/local/bin/bake-certs.sh && rm /usr/local/bin/bake-certs.sh

ENTRYPOINT [ "/wrapper" ]
