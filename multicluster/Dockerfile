ARG GO_VERSION=1.27.4
FROM golang:${GO_VERSION} AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /operator .

FROM scratch
COPY --from=build /operator /operator
USER 65532:65532
ENTRYPOINT ["/operator"]
