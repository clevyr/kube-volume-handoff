#syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.27.2-alpine AS builder
WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY internal internal
COPY *.go ./

ARG TARGETARCH
RUN --mount=type=cache,target=/root/.cache \
  GOARCH="$TARGETARCH" CGO_ENABLED=0 go build -ldflags='-w -s' -trimpath


FROM gcr.io/distroless/static:nonroot
COPY --from=builder /app/kube-volume-handoff /
ENTRYPOINT ["/kube-volume-handoff"]
