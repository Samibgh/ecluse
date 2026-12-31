# syntax=docker/dockerfile:1
FROM golang:1.26-trixie AS build
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=1 go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION}" \
      -o /out/ecluse ./cmd/ecluse
# Extensions are fetched here (network) so the runtime image works offline.
RUN /out/ecluse extensions install --dir /opt/ecluse/extensions \
 && find /opt/ecluse/extensions -type d -exec chmod 0755 {} + \
 && find /opt/ecluse/extensions -type f -exec chmod 0644 {} +

FROM debian:trixie-slim
LABEL org.opencontainers.image.title="Écluse" \
      org.opencontainers.image.source="https://github.com/Samibgh/ecluse" \
      org.opencontainers.image.licenses="Apache-2.0"
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd --gid 10001 ecluse \
 && useradd --uid 10001 --gid 10001 --no-create-home --home-dir /var/lib/ecluse \
      --shell /usr/sbin/nologin ecluse \
 && install -d -o ecluse -g ecluse -m 0750 /var/lib/ecluse \
 && install -d -m 0755 /etc/ecluse
COPY --from=build --chown=root:root /opt/ecluse/extensions /opt/ecluse/extensions
COPY --from=build /out/ecluse /usr/local/bin/ecluse
USER ecluse
WORKDIR /var/lib/ecluse
EXPOSE 8080
ENTRYPOINT ["ecluse"]
CMD ["serve","--config","/etc/ecluse/ecluse.yaml"]
