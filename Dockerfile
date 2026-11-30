FROM golang:1.27.4-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY *.go verify_page.html ./
RUN --network=none --mount=type=cache,id=tgbot-go-build,target=/root/.cache/go-build \
    go test -trimpath -tags 'netgo osusergo sqlite_omit_load_extension' ./...
RUN --network=none --mount=type=cache,id=tgbot-go-build,target=/root/.cache/go-build \
    go build -trimpath -tags 'netgo osusergo sqlite_omit_load_extension' \
    -ldflags '-s -w -linkmode external -extldflags -static' -o /out/tgbot .

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/tgbot /tgbot
USER 10001:10001
EXPOSE 8787
ENTRYPOINT ["/tgbot"]
