FROM golang:1.27.5-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/tentaicle-server ./cmd/tentaicle-server
COPY internal ./internal
RUN CGO_ENABLED=0 go build -mod=readonly -trimpath -o /tentaicle-server ./cmd/tentaicle-server

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /tentaicle-server /tentaicle-server
USER 10001:10001
ENTRYPOINT ["/tentaicle-server"]
