FROM golang:1.27-bookworm AS build
WORKDIR /src
COPY whatsapp-bridge/railway/go.* ./
RUN go mod download
COPY whatsapp-bridge/railway/*.go ./
RUN go test ./... && go build -trimpath -ldflags="-s -w" -o /wa .

FROM debian:bookworm-slim
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /wa /wa
ENV PORT=8080
ENTRYPOINT ["/wa"]
