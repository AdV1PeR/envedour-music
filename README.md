# Envedour Music

A Telegram bot that downloads high-quality music from a Spotify track link or from any popular streaming service — Apple Music, Deezer, YouTube, SoundCloud, Yandex Music and more (via Soulseek or YouTube).

## Setup

1.  **Clone the repository**.
2.  **Install dependencies**:
    ```bash
    go mod tidy
    ```
3.  **Configure Environment**:
    *   Copy `.env.example` to `.env`:
        ```bash
        cp .env.example .env
        ```
    *   Open `.env` and paste your Telegram Bot Token:
        ```env
        TELEGRAM_BOT_TOKEN=123456:ABC-DEF1234ghIkl-zyx57W2v1u123ew11
        ```
    *   *Note: Using a `.env` file prevents your token from being saved in your shell history.*

## Download sources

Downloads go through a chain of sources (order configurable with
`DOWNLOAD_SOURCES`, default `soulseek,youtube`). The first source that
produces a file passing the duration check wins:

1.  **Soulseek** — lossless FLAC/MP3-320 through a local
    [slskd](https://github.com/slskd/slskd) instance. The bot searches the
    network, picks the best candidate (lossless first, matching artist/title
    and duration, peers with free upload slots preferred) and waits for the
    transfer. Peer speeds vary: a track usually arrives within a minute or two.
2.  **YouTube** — the availability fallback. Requires the `yt-dlp` binary
    (`YTDLP_BIN`) and `ffmpeg`. Produces MP3 320 kbps with embedded tags and
    cover art; results are filtered to ±6 seconds of the Spotify duration.

Every downloaded file is additionally validated with `ffprobe` against the
Spotify track length (±15 s, or at least 60 s when the length is unknown), so
previews and wrong-version rips never reach the user.

### slskd setup

```bash
mkdir -p ~/services/slskd ~/slskd-downloads ~/slskd-incomplete
cat > ~/services/slskd/docker-compose.yml <<'YAML'
services:
  slskd:
    image: slskd/slskd:latest
    container_name: slskd
    restart: unless-stopped
    cpus: 1.5
    mem_limit: 512m
    ports:
      - "127.0.0.1:5030:5030"
    volumes:
      - ./slskd.yml:/app/slskd.yml
      - /home/adviper/slskd-downloads:/app/downloads
      - /home/adviper/slskd-incomplete:/app/incomplete
YAML
cat > ~/services/slskd/slskd.yml <<'YAML'
directories:
  downloads: /app/downloads
  incomplete: /app/incomplete
web:
  port: 5030
  authentication:
    api_keys:
      bot:
        key: CHANGE_ME
        role: ReadWrite
soulseek:
  username: YOUR_UNIQUE_NICK
  password: YOUR_PASSWORD
YAML
cd ~/services/slskd && docker compose up -d
```

The Soulseek account is registered automatically on the first login with an
unused nick. Point the bot at it in `.env`:

```env
SLSKD_URL=http://127.0.0.1:5030
SLSKD_API_KEY=CHANGE_ME
SLSKD_DOWNLOADS_DIR=/home/adviper/slskd-downloads
```

For faster transfers, forward TCP 50300 on the router to the host (passive
mode works without it, but many peers throttle passive clients).

## Local Telegram Bot API

To upload files larger than 50 MB, run a local `telegram-bot-api` server with the `--local` flag:

```bash
telegram-bot-api \
  --api-id=YOUR_API_ID \
  --api-hash=YOUR_API_HASH \
  --local \
  --dir=/var/lib/telegram-bot-api \
  --http-port=8081
```

Set `TELEGRAM_API_URL=http://127.0.0.1:8081` in `.env`. Without `--local`, Telegram returns `Request Entity Too Large (400)` for big uploads. The bot then falls back to MP3 320 kbps when `FALLBACK_TO_MP3=true` (the default) and `ffmpeg` is installed.

## Running

### Development
```bash
go run main.go
```

### Production (Optimized)
You can compile the bot into a standalone binary optimized for your system:

1.  **Run the build script**:
    ```bash
    ./build.sh
    ```
2.  **Run the binary**:
    ```bash
    ./envedour-music
    ```

## Systemd Service

To run the bot in the background on startup:

1.  **Copy the service file**:
    ```bash
    sudo cp envedour-music.service /etc/systemd/system/
    ```
2.  **Reload systemd**:
    ```bash
    sudo systemctl daemon-reload
    ```
3.  **Enable and Start**:
    ```bash
    sudo systemctl enable --now envedour-music.service
    ```
4.  **Check Status**:
    ```bash
    sudo systemctl status envedour-music.service
    ```

## Security Note

Never commit your `.env` file to Git. The `.gitignore` file is already set up to exclude it.
