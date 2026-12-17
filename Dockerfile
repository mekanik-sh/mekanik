# Builds both images from one file:
#   docker build --target manager -t <manager-image> .
#   docker build --target agent   -t <agent-image> .
ARG BASE_IMAGE=golang:1.26
FROM ${BASE_IMAGE} AS builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspace
COPY go.mod go.mod
COPY go.sum go.sum
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -o manager ./cmd/main.go && \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -o agent ./cmd/agent && \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -o gputest ./cmd/gputest

# The agent needs nsenter (util-linux) to run nvidia-smi and reboot in the
# host's namespaces, so it cannot use a distroless base.
FROM debian:stable-slim AS agent
COPY --from=builder /workspace/agent /agent
# The known-answer GPU test. The agent runs it in the host's namespaces, where
# the NVIDIA driver's libraries are.
COPY --from=builder /workspace/gputest /gputest
ENTRYPOINT ["/agent"]

FROM gcr.io/distroless/static:nonroot AS manager
WORKDIR /
COPY --from=builder /workspace/manager .
USER 65532:65532
ENTRYPOINT ["/manager"]
