#syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.27.2-alpine AS builder
WORKDIR /app

RUN apk add --no-cache git

COPY go.mod go.sum ./
RUN go mod download

RUN go install mvdan.cc/garble

COPY internal internal
COPY *.go ./

# Obfuscate only our own packages; obfuscating client-go would break its reflection-based API decoding.
ENV GOGARBLE='github.com/clevyr/kube-volume-handoff/**'
ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=cache,target=/root/.cache \
  CGO_ENABLED=0 GOOS="$TARGETOS" GOARCH="$TARGETARCH" \
  garble build -ldflags='-w -s' -trimpath


FROM gcr.io/distroless/static:nonroot
COPY --from=builder /app/kube-volume-handoff /
ENTRYPOINT ["/kube-volume-handoff"]
