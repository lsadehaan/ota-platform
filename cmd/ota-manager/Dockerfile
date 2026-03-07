FROM golang:1.22-alpine AS builder
RUN apk add --no-cache git
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o /ota-manager ./cmd/ota-manager

FROM alpine:3.19
RUN apk add --no-cache ca-certificates
COPY --from=builder /ota-manager /usr/local/bin/ota-manager
EXPOSE 8080
CMD ["ota-manager"]
