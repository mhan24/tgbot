FROM golang:1.27.4-bookworm AS test
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY *.go verify_page.html ./
RUN --network=none --mount=type=cache,id=tgbot-go-build,target=/root/.cache/go-build \
    go test -race -trimpath -tags 'netgo osusergo sqlite_omit_load_extension' ./...

FROM test AS build
RUN --network=none --mount=type=cache,id=tgbot-go-build,target=/root/.cache/go-build \
    go build -trimpath -tags 'netgo osusergo sqlite_omit_load_extension' \
    -ldflags '-s -w -linkmode external -extldflags -static' -o /out/tgbot . && \
    install -d -o 10001 -g 10001 -m 0700 /out/var/lib/tgbot

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/tgbot /tgbot
COPY --from=build /out/var/lib /var/lib
WORKDIR /var/lib/tgbot
USER 10001:10001
EXPOSE 8787
HEALTHCHECK --interval=30s --timeout=5s --start-period=30s --start-interval=3s CMD ["/tgbot", "--healthcheck"]
ENTRYPOINT ["/tgbot"]
