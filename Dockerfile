FROM node:22-bookworm-slim AS frontend
WORKDIR /app
RUN corepack enable && corepack prepare pnpm@10.33.2 --activate
COPY package.json pnpm-lock.yaml ./
RUN pnpm install --frozen-lockfile
COPY . .
RUN pnpm type && pnpm lint && pnpm build

FROM golang:1.24-bookworm AS backend
WORKDIR /src/server
COPY server/go.mod server/go.sum ./
RUN go mod download
COPY server/ ./
RUN go test -v ./... && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /out/yuai-chat-server .

FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /srv
COPY --from=backend /out/yuai-chat-server /yuai-chat-server
COPY --from=frontend /app/dist /srv/www
ENV LISTEN_ADDR=:8080 \
    STATIC_DIR=/srv/www \
    DATA_DIR=/data
EXPOSE 8080
USER 65532:65532
ENTRYPOINT ["/yuai-chat-server"]
