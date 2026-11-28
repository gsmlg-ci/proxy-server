FROM golang:1.26-alpine AS builder

ENV GO111MODULE=on

COPY ./ /app

WORKDIR /app

RUN apk add --no-cache --update make \
    && make build

FROM alpine:latest

RUN apk add --no-cache ca-certificates

ARG DATE

ENV BUILD_DATE=$DATE

LABEL maintainer="Jonathan Gao <gsmlg.com@gmail.com>"
LABEL org.opencontainers.image.title="pac-server"
LABEL org.opencontainers.image.authors="Jonathan Gao <gsmlg.com@gmail.com>"
LABEL org.opencontainers.image.description="A simple PAC (Proxy Auto-Configuration) server"
LABEL org.opencontainers.image.licenses=MIT

LABEL org.opencontainers.image.source="https://github.com/gsmlg-ci/proxy-server"

COPY --from=builder /app/pac-server /bin/pac-server

CMD ["-s", "PROXY 127.0.0.1:3128", "-h", ":1080"]
ENTRYPOINT ["/bin/pac-server"]
