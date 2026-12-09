# Devnet image for the STC node (geth with stcons).
# The build context is the node source tree, so the same Dockerfile builds any
# checkout (base commit, feature branch, ...):
#   docker build -f scripts/devnet/Dockerfile -t stc-geth-devnet:local <source dir>
# build.ps1 wraps this.

FROM golang:1.26-alpine AS builder

RUN apk add --no-cache gcc g++ musl-dev linux-headers git

WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .

# blst needs the portable build flags on generic CPUs; -p keeps the build inside
# a small Docker Desktop memory budget.
ENV CGO_ENABLED=1 \
    CGO_CFLAGS="-O -D__BLST_PORTABLE__" \
    CGO_CFLAGS_ALLOW="-O -D__BLST_PORTABLE__" \
    GOFLAGS="-buildvcs=false"
ARG GO_BUILD_PARALLEL=4
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go build -p ${GO_BUILD_PARALLEL} -trimpath -o /out/geth ./cmd/geth

FROM alpine:3.21
RUN apk add --no-cache ca-certificates libstdc++ libgcc bash curl jq
COPY --from=builder /out/geth /usr/local/bin/geth
ENTRYPOINT ["geth"]
