FROM golang:1.27.4-trixie@sha256:0265811751813d84b20ece57dc7af6c2f9832595c5e8dc3d138f05aca9f9bf28 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY harness/ harness/
COPY internal/ internal/
ARG REV=dev
ARG OPENCODE_GO_ENABLED=true
RUN tags=""; if [ "$OPENCODE_GO_ENABLED" = false ]; then tags=disable_opencode_go; fi; \
    CGO_ENABLED=1 go build -tags="$tags" -trimpath -buildvcs=false -ldflags "-X main.version=${REV}" -o /out/unreal-agent-runner ./cmd/unreal-agent-runner

# Debian 13.7 (trixie), image build 2026-09-18.
FROM debian:trixie-slim@sha256:a99cfc517144bc59b1978475ec53b46ecabec7e43635402ee5b77cc54cd1b20a
RUN apt-get update && apt-get install -y --no-install-recommends bash ca-certificates git tini \
    && rm -rf /var/lib/apt/lists/* \
    && mkdir -p /workspace /home/agent /state \
    && chmod 1777 /state \
    && chown 10001:10001 /workspace /home/agent
COPY --from=build /out/unreal-agent-runner /usr/local/bin/unreal-agent-runner
COPY LICENSE /usr/share/doc/unreal-agent/LICENSE
ENV HOME=/home/agent SHELL=/bin/bash XDG_STATE_HOME=/state
USER 10001:10001
WORKDIR /workspace
ENTRYPOINT ["/usr/bin/tini", "--", "unreal-agent-runner"]
