# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.27.4-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS="$TARGETOS" GOARCH="$TARGETARCH" \
    go build -trimpath -buildvcs=false -o /out/miniflux-folo .

FROM gcr.io/distroless/static-debian12:nonroot
LABEL org.opencontainers.image.source="https://github.com/EiraWalker/foloscale-server" \
      org.opencontainers.image.title="FoloScale server" \
      org.opencontainers.image.description="Miniflux-derived FoloScale server with built-in Folo Web" \
      org.opencontainers.image.licenses="Apache-2.0 AND AGPL-3.0-only"
COPY --from=build --chmod=755 /out/miniflux-folo /usr/local/bin/miniflux-folo
COPY --from=folo-web --chmod=u=rwX,go=rX / /srv/folo-web/
COPY LICENSE /usr/share/doc/foloscale/miniflux.LICENSE
ENV LISTEN_ADDR=0.0.0.0:8080 FOLO_WEB_DIR=/srv/folo-web
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/miniflux-folo"]
