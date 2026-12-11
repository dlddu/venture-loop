# syntax=docker/dockerfile:1.7
FROM golang:1.24-bookworm AS builder
WORKDIR /src
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
COPY go.mod ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/venture-loop .

FROM gcr.io/distroless/static-debian12:nonroot
ENV LISTEN_ADDR=0.0.0.0:8080 DATA_DIR=/data
EXPOSE 8080
# runAsNonRoot 가 확인할 수 있게 숫자 UID 를 쓴다(distroless nonroot = 65532).
USER 65532:65532
COPY --from=builder /out/venture-loop /usr/local/bin/venture-loop
ENTRYPOINT ["/usr/local/bin/venture-loop"]
