# Envedour Music

A self-hosted Telegram bot that delivers music: send a track link from any
popular streaming service — or just a title — and get a properly tagged audio
file back. FLAC when the Soulseek network has it, MP3 320 kbps from YouTube
when it doesn't.

> ⚠️ **Disclaimer**: use with a valid account on the respective services and
> only for music you have the right to download. This project is intended for
> personal, homelab use.

## How it works

Send the bot a link (Spotify, Apple Music, Deezer, YouTube, SoundCloud,
Yandex Music, …) or type a title. Every request runs through a source chain,
and the first result that passes validation wins:

1. **Soulseek** — lossless FLAC through a local
   [slskd](https://github.com/slskd/slskd) instance. The bot searches the
   network, ranks candidates (lossless first, artist/title/duration matching,
   free upload slots preferred) and retries the next peer on failure.
2. **YouTube / SoundCloud** — direct download of an exact upload or a ranked
   search fallback via [yt-dlp](https://github.com/yt-dlp/yt-dlp): MP3 320 kbps
   with embedded tags and cover art.

Every delivered file is validated with `ffprobe` against the expected track
length (±15 s, or ≥60 s when unknown), so 30-second previews, TV-size rips and
wrong uploads never reach you.

### Highlights

* **Multi-service links** — Spotify, Apple Music, Deezer and more; tracklists
  resolved via the song.link catalog and platform APIs.
* **Universal search** — plain text queries fan out to Spotify, YouTube and
  SoundCloud in one ranked list; `/find`, `/yt` and `/album` for targeted
  searches.
* **Albums** — send an album/playlist link or use `/album <query>`; get the
  whole album as an uncompressed ZIP (cover included) or one track per message.
* **Removed tracks** — when a song disappears from streaming catalogs, it
  usually still lives on YouTube or SoundCloud; the bot searches those
  directly, skipping premieres, reaction videos and sped-up reuploads.
* **Correct metadata** — artist, title, cover art and duration are embedded
  into the file (FLAC/MP3), and Telegram messages show them properly.
* **Resource-aware** — bounded concurrency, exec timeouts, search caches,
  ffprobe duration validation and periodic sweeps of temp files. Designed for
  a 4 GB ARM SBC.

## Commands

| Command | Description |
| --- | --- |
| `/find <query>` | Universal search: Spotify + YouTube + SoundCloud in one list |
| `/yt <query>` | YouTube + SoundCloud only (tracks removed from streaming) |
| `/album <query>` | Find an album and download it whole |
| `/stop` | Cancel your own running downloads in this chat |
| `/stop_all` | Admin only: cancel every active download |
| `/help` | Full reference |

## Setup

1.  **Install dependencies**: Go 1.22+, `yt-dlp` and `ffmpeg` on the host.
2.  **Configure the environment**:
    ```bash
    cp .env.example .env   # then edit: bot token, slskd URL/key, paths
    ```
3.  **Run**:
    ```bash
    go run .
    ```

### Environment variables

| Variable | Purpose |
| --- | --- |
| `TELEGRAM_BOT_TOKEN` | Bot token from @BotFather (required) |
| `TELEGRAM_API_URL` | Local `telegram-bot-api` endpoint for >50 MB uploads |
| `DOWNLOAD_SOURCES` | Source chain, default `soulseek,youtube` |
| `SLSKD_URL`, `SLSKD_API_KEY`, `SLSKD_DOWNLOADS_DIR` | slskd instance |
| `YTDLP_BIN`, `FFMPEG_BIN`, `FFPROBE_BIN` | External tool paths |
| `YOUTUBE_COOKIES` | Netscape cookie file for yt-dlp (avoids 403 / missing formats) |
| `ALLOWED_USER_IDS` | Comma-separated Telegram user ids; empty = open bot |
| `ADMIN_USER_IDS` | Ids allowed to run `/stop_all` (falls back to `ALLOWED_USER_IDS`) |
| `QUEUE_MAX_WAIT` | Max time a request waits for a pipeline slot (default `15m`) |
| `DOWNLOAD_JOB_TIMEOUT` | Max duration of one download job (default `10m`) |
| `ENVEDOUR_TMPDIR` | Temp directory (default `/var/tmp`) |
| `FALLBACK_TO_MP3` | Convert to MP3 when Telegram rejects FLAC |

See `.env.example` for the full list.

### Security notes

* The bot is designed to be run **privately**: set `ALLOWED_USER_IDS` to your
  Telegram user id so strangers cannot drive the download pipelines. When the
  variable is unset, the bot logs the ids of everyone who writes to it — grab
  yours from the log and add it.
* All user text reaches external tools only through argv lists (no shell) and
  sanitized file names; error messages shown in chat are stripped of host
  paths.
* Keep `.env` out of git (`gitignore` handles it) and `chmod 600` it on the
  host.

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
    logging:
      driver: json-file
      options:
        max-size: "10m"
        max-file: "3"
    ports:
      - "127.0.0.1:5030:5030"
    volumes:
      - ./slskd.yml:/app/slskd.yml
      - ~/slskd-downloads:/app/downloads
      - ~/slskd-incomplete:/app/incomplete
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
SLSKD_DOWNLOADS_DIR=~/slskd-downloads
```

For faster transfers, forward TCP 50300 on the router to the host (passive
mode works without it, but many peers throttle passive clients).

### Inline mode

Enable inline mode once via @BotFather (`/setinline`, placeholder
"поиск музыки…") — then typing `@<botusername> <query>` in **any** chat
shows search candidates with covers; picking one downloads the track and
posts the audio right into that chat.

### Local Telegram Bot API

To deliver files larger than 50 MB, run a local `telegram-bot-api` server:

```bash
telegram-bot-api \
  --api-id=YOUR_API_ID \
  --api-hash=YOUR_API_HASH \
  --local \
  --dir=/var/lib/telegram-bot-api \
  --http-port=8081
```

… and set `TELEGRAM_API_URL=http://127.0.0.1:8081` in `.env`. Without it,
Telegram rejects large uploads; the bot then falls back to MP3 320 kbps when
`FALLBACK_TO_MP3=true` (the default) and `ffmpeg` is installed.

## Systemd

See `envedour-music.service` for a hardened unit (non-root user, read-only
`/home`, capped memory). Typical install:

```bash
sudo cp envedour-music.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now envedour-music.service
```

## Deploying updates

`./deploy.sh <host>` cross-compiles for ARM64, stages the binary and sources
on the target host and prints the single `sudo install …` command that swaps
the binary and restarts the service.

## License

[MIT](LICENSE) — do whatever you want, at your own responsibility.
