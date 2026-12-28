FROM golang:1.25-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/wardstone ./cmd/wardstone-tui

FROM debian:bookworm-slim
# Poppler, Bubblewrap and prlimit are only used to read PDF evidence. The PDF
# sandbox needs unprivileged user namespaces; where the container runtime blocks
# them, PDFs become a recorded evidence gap and everything else still works.
RUN apt-get update \
    && apt-get install -y --no-install-recommends bubblewrap ca-certificates poppler-utils util-linux \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --system --uid 10001 --no-create-home --shell /usr/sbin/nologin wardstone
COPY --from=build /out/ /usr/local/bin/
WORKDIR /app
USER 10001
ENV WARDSTONE_LISTEN_ADDRESS=0.0.0.0:8080
EXPOSE 8080
ENTRYPOINT ["wardstone"]
