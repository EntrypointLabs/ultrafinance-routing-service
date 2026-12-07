# Builds the routing service into a distroless image that runs as a non-root user; migrations are embedded in the binary.
# go.mod replaces ultrafinance-kit with ../ultrafinance-kit, so build from the folder holding both repos:
#   docker build -f Ultrafinance-routing-service/Dockerfile -t ultrafinance-routing-service .
# Run migrations with the same image: docker run ... ultrafinance-routing-service migrate
# GO_VERSION follows go.mod; GOTOOLCHAIN and RUNTIME_IMAGE exist only to test builds against other local images.

ARG GO_VERSION=1.27.4
ARG RUNTIME_IMAGE=gcr.io/distroless/static-debian12:nonroot

FROM golang:${GO_VERSION}-alpine AS build
ARG GOTOOLCHAIN=local
ENV GOTOOLCHAIN=${GOTOOLCHAIN} CGO_ENABLED=0 GOOS=linux
WORKDIR /src
COPY ultrafinance-kit/go.mod ultrafinance-kit/go.sum ./ultrafinance-kit/
COPY Ultrafinance-routing-service/go.mod Ultrafinance-routing-service/go.sum ./Ultrafinance-routing-service/
WORKDIR /src/Ultrafinance-routing-service
RUN go mod download
COPY ultrafinance-kit /src/ultrafinance-kit
COPY Ultrafinance-routing-service /src/Ultrafinance-routing-service
RUN --mount=type=cache,target=/root/.cache/go-build go build -trimpath -ldflags="-s -w" -o /out/routing ./cmd/routing

FROM ${RUNTIME_IMAGE}
COPY --from=build /out/routing /routing
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/routing"]
