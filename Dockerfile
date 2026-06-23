# Tiny static build → scratch image (~a few MB). Lightweight enough for any $5 VM / cron / Lambda.
FROM golang:1.24-alpine AS build
WORKDIR /src
COPY . .
# VERSION is stamped into the binary (-version flag + User-Agent). Pass via
#   docker build --build-arg VERSION=v1.2.3 .
ARG VERSION=docker
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /modelprobe .

FROM scratch
# CA certs so HTTPS to your gateway works.
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /modelprobe /modelprobe
ENTRYPOINT ["/modelprobe"]
