#!/bin/bash
# Deploys the bot to the Orange Pi: cross-compiled build, source sync,
# slskd resource limits and cleanup of on-device build tools.
# Usage: ./deploy.sh [host]   (default host: opiadv)
set -euo pipefail

HOST=${1:-opiadv}
REMOTE_DIR=/home/adviper/services/envedour-music

echo "📦 Building arm64 binary locally..."
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags="-s -w" -o envedour-music .

echo "📤 Syncing sources to $HOST (staged in /tmp/envedour-deploy)..."
ssh "$HOST" "mkdir -p /tmp/envedour-deploy/downloader /tmp/envedour-deploy/spotify"
ssh "$HOST" "chmod 600 $REMOTE_DIR/.env 2>/dev/null || true"
scp -q main.go metadata.go metadata_test.go go.mod go.sum README.md .env.example build.sh envedour-music.service "$HOST:/tmp/envedour-deploy/"
scp -q downloader/*.go "$HOST:/tmp/envedour-deploy/downloader/"
scp -q spotify/*.go "$HOST:/tmp/envedour-deploy/spotify/"

echo "📤 Uploading binary to staging (dir is owned by the service user)..."
ssh "$HOST" "mkdir -p /tmp/envedour-deploy"
scp -q envedour-music "$HOST:/tmp/envedour-deploy/envedour-music"
ssh "$HOST" "chmod +x /tmp/envedour-deploy/envedour-music"

echo "🔧 Applying slskd resource limits + log caps..."
ssh "$HOST" "grep -q 'max-size' ~/services/slskd/docker-compose.yml || python3 - <<'PYEOF'
src = open('/home/adviper/services/slskd/docker-compose.yml').read()
if 'max-size' not in src:
    src = src.replace('    ports:', '    logging:\n      driver: json-file\n      options:\n        max-size: \"10m\"\n        max-file: \"3\"\n    ports:', 1)
    open('/home/adviper/services/slskd/docker-compose.yml', 'w').write(src)
    print('log limits added')
PYEOF"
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
echo "  ssh -t $HOST 'sudo install -o envedour-music -g envedour-music -m 755 /tmp/envedour-deploy/envedour-music $REMOTE_DIR/envedour-music && sudo systemctl restart envedour-music'"
