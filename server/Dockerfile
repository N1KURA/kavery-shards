# Dockerfile сервера Shards (MVP-1).
FROM golang:1.22-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o /out/shards ./cmd/shards

FROM alpine:3.20
RUN adduser -D -u 10001 shards
COPY --from=build /out/shards /usr/local/bin/shards
USER shards
EXPOSE 8080
ENTRYPOINT ["shards"]
