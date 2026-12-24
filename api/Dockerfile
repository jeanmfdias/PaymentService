FROM golang:1.24-bookworm AS base
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .

# Usado por "docker compose run --rm testes". Debian porque -race exige cgo.
FROM base AS testes
CMD ["go", "test", "-race", "-count=1", "./..."]

FROM base AS build
RUN CGO_ENABLED=0 go build -o /out/ ./cmd/api ./cmd/worker

FROM alpine:3.20
RUN adduser -D -H app
COPY --from=build /out/ /usr/local/bin/
USER app
EXPOSE 8080
CMD ["api"]
