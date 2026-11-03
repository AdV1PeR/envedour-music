#!/bin/bash
# Deploys the bot to the Orange Pi: cross-compiled build, source sync,
# slskd resource limits and cleanup of on-device build tools.
# Usage: ./deploy.sh [host]   (default host: opiadv)
set -euo pipefail

HOST=${1:-opiadv}
REMOTE_DIR=/home/adviper/services/envedour-music

echo "📦 Building arm64 binary locally..."
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags="-s -w" -o envedour-music .

echo "📤 Syncing sources to $HOST..."
ssh "$HOST" "mkdir -p $REMOTE_DIR/downloader $REMOTE_DIR/spotify"
scp -q main.go metadata.go metadata_test.go go.mod go.sum README.md .env.example build.sh envedour-music.service "$HOST:$REMOTE_DIR/"
scp -q downloader/*.go "$HOST:$REMOTE_DIR/downloader/"
scp -q spotify/*.go "$HOST:$REMOTE_DIR/spotify/"

echo "📤 Uploading binary (atomic rename)..."
scp -q envedour-music "$HOST:$REMOTE_DIR/envedour-music.new"
ssh "$HOST" "chmod +x $REMOTE_DIR/envedour-music.new && mv $REMOTE_DIR/envedour-music.new $REMOTE_DIR/envedour-music"

echo "🔧 Applying slskd resource limits (cpus 1.5, mem 512m)..."
ssh "$HOST" "cat > ~/services/slskd/docker-compose.yml <<'EOF'
services:
  slskd:
    image: slskd/slskd:latest
    container_name: slskd
    restart: unless-stopped
    cpus: 1.5
    mem_limit: 512m
    ports:
      - \"127.0.0.1:5030:5030\"
    volumes:
      - ./slskd.yml:/app/slskd.yml
      - /home/adviper/slskd-downloads:/app/downloads
      - /home/adviper/slskd-incomplete:/app/incomplete
EOF
cd ~/services/slskd && docker compose up -d 2>&1 | tail -1"

echo "🧹 Removing on-device Go toolchain (builds happen locally)..."
ssh "$HOST" "rm -rf ~/go-toolchain ~/go-test"

echo "✅ Deployed. Current service state:"
ssh "$HOST" "systemctl is-active envedour-music; docker ps --format '{{.Names}}: {{.Status}}' | grep slskd"

echo
echo "NEXT STEP (needs your sudo):"
echo "  ssh -t $HOST 'sudo systemctl restart envedour-music'"
