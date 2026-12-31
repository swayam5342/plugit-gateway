FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
ARG VERSION=devel
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.buildVersion=${VERSION}" -o /plugit-gateway .

# No shell, no package manager, not root. It has the CA certificates.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /plugit-gateway /plugit-gateway
EXPOSE 8080 9090
ENTRYPOINT ["/plugit-gateway"]
CMD ["serve", "-config", "/config/gateway.json"]
