# Base images are pinned by version and digest: a rebuild gets the same
# toolchain, and a retagged image cannot slip in. Bump both together, with the
# go directive of go.mod (docker buildx imagetools inspect golang:<tag>).
FROM golang:1.26.12-alpine@sha256:d34389256c71ba781b9caf896befc399bc5327885fe91de8d3edf449a6c04b2c AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 go build \
      -trimpath \
      -tags timetzdata \
      -ldflags='-s -w' \
      -o /omega ./cmd/omega

# /tmp: a scratch image has none, yet SQLite needs a writable temporary
# directory (table rebuilds in migrations, large sorts: SQLITE_IOERR_GETTEMPPATH
# otherwise), and so do Go's os.TempDir users (multipart uploads).
RUN adduser -D -u 10001 omega \
 && mkdir -p /data/database /data/storage/app /data/tmp \
 && chown -R 10001:10001 /data \
 && chmod 1777 /data/tmp


FROM scratch AS api

# The commit the image is built from (CI passes github.sha; by hand:
# --build-arg COMMIT=$(git rev-parse HEAD)), set as the revision label.
ARG COMMIT=dev
LABEL org.opencontainers.image.source="https://github.com/qodbox/omega" \
      org.opencontainers.image.revision="${COMMIT}" \
      org.opencontainers.image.licenses="MIT"

COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /etc/passwd /etc/passwd
COPY --from=build /omega /omega
COPY --from=build /src/config /config
COPY --from=build /src/LICENSE /src/THIRD_PARTY_NOTICES /licenses/
COPY --from=build --chown=10001:10001 /data/database /database
COPY --from=build --chown=10001:10001 /data/storage /storage
COPY --from=build --chown=10001:10001 --chmod=1777 /data/tmp /tmp

# Numeric, so the runtime needs no passwd lookup (the omega user of /etc/passwd).
USER 10001:10001
WORKDIR /

VOLUME ["/database", "/storage"]
EXPOSE 3000

ENV APP_ENV=production \
    APP_HOST=0.0.0.0 \
    APP_PORT=3000 \
    DB_SQLITE_PATH=/database/omega.db \
    STORAGE_ROOT=/storage/app

# The image is FROM scratch (no shell, curl or wget): the binary probes itself.
# `omega health` asks GET /api/health on 127.0.0.1:$APP_PORT and exits 0 on a
# 200, 1 otherwise. For `serve` only: a worker or scheduler started from this
# image has no HTTP listener, compose.yaml turns the check off for them.
HEALTHCHECK --interval=30s --timeout=5s --start-period=30s --retries=3 CMD ["/omega", "health"]

ENTRYPOINT ["/omega"]
CMD ["serve"]
