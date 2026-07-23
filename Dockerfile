FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
RUN CGO_ENABLED=0 go test ./... \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/yggdrasil-ui ./cmd/yggdrasil-ui

FROM alpine:3.22
RUN apk add --no-cache iproute2 jq \
    && apk add --no-cache --no-scripts yggdrasil
COPY --from=build /out/yggdrasil-ui /usr/local/bin/yggdrasil-ui
COPY scripts/start-yggdrasil.sh /usr/local/bin/start-yggdrasil
RUN chmod 0755 /usr/local/bin/start-yggdrasil
VOLUME ["/var/lib/yggdrasil-ui", "/var/lib/yggdrasil"]
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/yggdrasil-ui"]

