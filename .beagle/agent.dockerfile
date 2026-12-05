ARG BASE=alpine:3

FROM ${BASE}

ARG AUTHOR=mengkzhaoyun@gmail.com
ARG VERSION
ARG TARGETOS
ARG TARGETARCH

LABEL author=${AUTHOR} version=${VERSION}

RUN set -ex && \
    apk add --no-cache ca-certificates tzdata && \
    mkdir -p /app/data/state /var/run/beagle-signal /etc/kubernetes/config /etc/kubernetes/data/signaling

COPY bin/signal_agent-${TARGETOS}-${TARGETARCH} /usr/local/bin/signal_agent

WORKDIR /app/data

ENV SIGNAL_STATE_DIR=/app/data/state

VOLUME ["/app/data"]

ENTRYPOINT ["/usr/local/bin/signal_agent"]
CMD ["-c", "/app/data/agent.toml"]
