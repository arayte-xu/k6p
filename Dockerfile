# build
FROM golang:1.22-alpine AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/k6p-server ./cmd/k6p-server

# runtime
FROM alpine:3.20
RUN adduser -D -u 10001 k6p
USER k6p
COPY --from=build /out/k6p-server /usr/local/bin/k6p-server
EXPOSE 8080
ENTRYPOINT ["k6p-server"]
