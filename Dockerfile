FROM golang:1.26-alpine AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/gdrive ./cmd/server

FROM alpine:3.21

RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -g 10001 -S appgroup \
    && adduser -u 10001 -S -G appgroup -H appuser \
    && mkdir -p /data/blobs \
    && chown -R 10001:10001 /data

COPY --from=builder /out/gdrive /usr/local/bin/gdrive

ENV ADDR=":8080" \
    STORAGE_DIR="/data/blobs"

EXPOSE 8080
USER 10001:10001
VOLUME ["/data/blobs"]

ENTRYPOINT ["/usr/local/bin/gdrive"]
