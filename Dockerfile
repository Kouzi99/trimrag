# cross-compile on the build platform, only the tiny final stage runs per target arch
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
ARG TARGETOS TARGETARCH VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /trimrag ./cmd/trimrag

FROM alpine:3.22
LABEL org.opencontainers.image.source=https://github.com/Kouzi99/trimrag \
      org.opencontainers.image.description="Permission-aware knowledge base MCP server" \
      org.opencontainers.image.licenses=Apache-2.0
RUN apk add --no-cache git ca-certificates && adduser -D -u 10001 trimrag && mkdir /cache && chown trimrag /cache
USER trimrag
COPY --from=build /trimrag /usr/local/bin/trimrag
EXPOSE 8000
ENTRYPOINT ["trimrag"]
CMD ["serve", "-c", "/etc/trimrag/trimrag.yaml"]
