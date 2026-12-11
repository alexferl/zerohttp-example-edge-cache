FROM golang:1.27.5-alpine AS builder

WORKDIR /build

RUN apk add --no-cache git

# Copy the workspace too: while v2 is unreleased, go.work and .deps supply the
# local modules. After release, a plain go.mod build works without them.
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
