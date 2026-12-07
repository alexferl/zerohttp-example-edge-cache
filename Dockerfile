FROM golang:1.27.4-alpine AS builder

WORKDIR /build

RUN apk add --no-cache git

COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG GOOS=linux
ARG GOARCH=amd64

ENV GOOS=$GOOS
ENV GOARCH=$GOARCH

RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /build/edge ./cmd/edge && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /build/origin ./cmd/origin

FROM gcr.io/distroless/static-debian13:nonroot

WORKDIR /

COPY --from=builder /build/edge /edge
COPY --from=builder /build/origin /origin

EXPOSE 8080 9090

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
    CMD ["/edge", "--healthcheck"]

USER nonroot:nonroot

ENTRYPOINT ["/edge"]
