# One image with the bench binaries: sipbench (the runner), mockbackend, lkagent (a stand-in LiveKit agent) and
# mockivr (an IVR application).
# The build stage runs on the build machine's own platform and cross-compiles for the target.
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
# BuildKit cache mounts, as in the operator's Dockerfile: a rebuild compiles only what changed.
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    export CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
 && go build -trimpath -ldflags="-s -w" -o /out/sipbench ./cmd/sipbench \
 && go build -trimpath -ldflags="-s -w" -o /out/mockbackend ./cmd/mockbackend \
 && go build -trimpath -ldflags="-s -w" -o /out/lkagent ./cmd/lkagent \
 && go build -trimpath -ldflags="-s -w" -o /out/mockivr ./cmd/mockivr

FROM alpine:3.22
# tc and ip impair the runner's own traffic for the netem scenarios, and need NET_ADMIN, which only the runner's
# container is given (compose.yaml, k8s/runner-job.yaml). The runner, as the non-root bench user, holds it through
# a file capability (permitted only, so it starts the same without NET_ADMIN) and passes it to tc and ip as an
# ambient capability; ip ignores file capabilities on itself.
# apk upgrade: security fixes Alpine has released since its image was last rebuilt.
RUN apk upgrade --no-cache && apk add --no-cache iproute2 libcap-setcap
RUN adduser -D -u 10001 bench
COPY --from=build /out/ /usr/local/bin/
RUN setcap cap_net_admin+p /usr/local/bin/sipbench && apk del --no-cache libcap-setcap
COPY backends /bench/backends
COPY scenarios /bench/scenarios
WORKDIR /bench
USER bench
ENTRYPOINT ["sipbench"]
CMD ["run", "scenarios"]
