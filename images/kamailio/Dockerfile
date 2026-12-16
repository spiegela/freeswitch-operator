# The edge's Kamailio: the pinned kamailio-ci image with its tls module rebuilt from the same release's source,
# plus patches/: today, verify_server_name, so a client profile checks the name in the peer's certificate (#53,
# docs/tls-srtp.md). Only tls.so changes, and app_python3 is dropped; everything else is upstream's image as pinned.
#
# Drop this image, and go back to kamailio-ci itself, once a Kamailio release the edge can run includes
# verify_server_name (upstream f9ef0ddd23, on master since 2026-10-23; not in 6.0.9 or 6.1.6).
#
#   docker build -t kamailio:dev images/kamailio      (make kamailio-image; published as ghcr.io/spiegela/kamailio)
#
# The build stage is the same Alpine release as the base, so tls.so links against the same libssl3, and it builds
# from the commit the base's version tag names, with CMake and Kamailio's default options, as upstream builds the
# base: the core refuses a module whose version string (aarch64/Linux, from CMake) or build flags (kamailio -V)
# differ from its own.

ARG KAMAILIO_BASE=ghcr.io/kamailio/kamailio-ci:6.0-alpine@sha256:b3f60a1d3f3dd0602cb750859c2ac1458ae4159d0678ab31b22f6c598f8eca9f

FROM alpine:3.24.1@sha256:28bd5fe8b56d1bd048e5babf5b10710ebe0bae67db86916198a6eec434943f8b AS build
ARG KAMAILIO_VERSION=6.0.8
ARG KAMAILIO_COMMIT=73c93991e31cea52304b96e7bc5b3d1c9f3caa33
RUN apk add --no-cache bison build-base cmake flex git linux-headers lksctp-tools-dev openssl-dev zlib-dev
RUN git clone --quiet --depth 1 --branch "$KAMAILIO_VERSION" https://github.com/kamailio/kamailio.git /src \
 && test "$(git -C /src rev-parse HEAD)" = "$KAMAILIO_COMMIT"
COPY patches/ /patches/
WORKDIR /src
RUN for p in /patches/*.patch; do git apply --verbose "$p"; done \
 && cmake -S . -B build -DCMAKE_BUILD_TYPE=Release -DINCLUDE_MODULES=tls >/dev/null \
 && cmake --build build --target tls -j"$(nproc)" >/dev/null \
 && find build -name tls.so -exec cp {} /tls.so \; \
 && strip /tls.so

FROM ${KAMAILIO_BASE}
# apk upgrade: security fixes Alpine has released since the base was built, libssl3 among them.
# app_python3 and its libpython go: the edge runs no Python, and the base copied libpython in without its package, so
# apk upgrade can't patch it.
RUN apk upgrade --no-cache \
 && rm /usr/lib/kamailio/modules/app_python3.so /usr/lib/libpython3*.so*
COPY --from=build /tls.so /usr/lib/kamailio/modules/tls.so
