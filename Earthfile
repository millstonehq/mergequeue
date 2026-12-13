VERSION 0.8
PROJECT millstonehq/mergequeue

deps:
    ARG NATIVEPLATFORM
    FROM --platform=$NATIVEPLATFORM golang:1.26.11-alpine@sha256:ae52b5bc6ed045a9ed26ab03dc19327a802a9cc9aa8b27ed57f5c6b60579b0bb
    WORKDIR /app

    ARG SRC_PATH=.
    COPY ${SRC_PATH}/go.* ./
    RUN go mod download

source:
    ARG SRC_PATH=.
    FROM +deps --SRC_PATH=$SRC_PATH
    COPY --dir ${SRC_PATH}/cmd ${SRC_PATH}/internal ./

test:
    ARG SRC_PATH=.
    FROM +source --SRC_PATH=$SRC_PATH
    RUN apk add --no-cache git
    RUN CGO_ENABLED=0 go vet ./...
    RUN CGO_ENABLED=0 go test ./...

build:
    ARG SRC_PATH=.
    FROM +source --SRC_PATH=$SRC_PATH
    ARG TARGETARCH
    ARG GOARCH=$TARGETARCH
    ARG version=dev
    RUN CGO_ENABLED=0 GOOS=linux GOARCH=$GOARCH go build -trimpath -ldflags="-s -w -X main.version=$version" -o /out/mq ./cmd/mq
    SAVE ARTIFACT /out/mq

image:
    ARG TARGETPLATFORM
    ARG TARGETARCH
    FROM --platform=$TARGETPLATFORM gcr.io/distroless/static:nonroot
    ARG SRC_PATH=.
    ARG tag=latest
    COPY (+build/mq --SRC_PATH=$SRC_PATH --GOARCH=$TARGETARCH --version=$tag) /mq
    ENTRYPOINT ["/mq"]

    SAVE IMAGE --push ghcr.io/millstonehq/mergequeue:$tag ghcr.io/millstonehq/mergequeue:main

publish:
    ARG SRC_PATH=.
    ARG --required tag
    BUILD --platform=linux/amd64 --platform=linux/arm64 +image --SRC_PATH=$SRC_PATH --tag=$tag
