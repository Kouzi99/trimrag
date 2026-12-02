FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /trimrag ./cmd/trimrag

FROM alpine:3.22
RUN apk add --no-cache git ca-certificates && adduser -D -u 10001 trimrag
USER trimrag
COPY --from=build /trimrag /usr/local/bin/trimrag
EXPOSE 8000
ENTRYPOINT ["trimrag"]
CMD ["serve", "-c", "/etc/trimrag/trimrag.yaml"]
