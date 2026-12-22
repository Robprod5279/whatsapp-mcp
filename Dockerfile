FROM golang:1.27-bookworm AS build
WORKDIR /src
COPY whatsapp-bridge/railway/go.* ./
RUN go mod download
COPY whatsapp-bridge/railway/*.go ./
RUN go test ./... && go build -trimpath -ldflags="-s -w" -o /wa .

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends poppler-utils tesseract-ocr tesseract-ocr-fra tesseract-ocr-eng ffmpeg util-linux && rm -rf /var/lib/apt/lists/*
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /wa /wa
ENV PORT=8080
ENTRYPOINT ["/wa"]
