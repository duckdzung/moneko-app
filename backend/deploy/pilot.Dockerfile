ARG GO_BUILDER
ARG API_RUNTIME
FROM --platform=$BUILDPLATFORM ${GO_BUILDER} AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
ENV GOTOOLCHAIN=local
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
    go build -mod=readonly -trimpath -buildvcs=false -o /out/moneko-api ./cmd/moneko-api

FROM ${API_RUNTIME}
COPY --from=build /out/moneko-api /moneko-api
USER 65532:65532
ENTRYPOINT ["/moneko-api"]
