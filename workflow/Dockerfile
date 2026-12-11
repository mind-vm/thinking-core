# The workflow binary as a container. Build from the repository root, because
# go.work builds this module against the core in the directory above it:
#
#   docker build -f workflow/Dockerfile -t thinking-core-workflow .
#
# Keep the Go version in step with the go directive in workflow/go.mod.
FROM golang:1.26-alpine AS build
WORKDIR /src
# The go.mod files first, so the module download is a cached layer.
COPY go.mod go.sum ./
COPY workflow/go.mod workflow/go.sum workflow/go.work workflow/go.work.sum ./workflow/
RUN cd workflow && go mod download
COPY . .
ARG VERSION=dev
# CGO off: pgx and River are pure Go, which lets the runtime image be static.
RUN cd workflow && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/workflow ./cmd/workflow

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/workflow /workflow
EXPOSE 8080
# `serve` applies the schema first (guarded by an advisory lock, so several
# replicas starting together are safe) and listens on :8080 by default.
ENTRYPOINT ["/workflow"]
CMD ["serve", "--role=all", "--listen=:8080"]
