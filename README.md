<h1>Plunder</h1>

Self-hosted torrent streaming for [Tortuga](https://usetortuga.app) and [Stremio](https://www.stremio.com). Plunder is a
Stremio addon that sits in front of the torrent addons you already use and turns their streams into plain HTTP links
served from your own machine, behind your VPN. It provides no content of its own.

<p>
  <a href="#quick-start">Quick start</a> ·
  <a href="#configuration">Configuration</a> ·
  <a href="#troubleshooting">Troubleshooting</a> ·
  <a href="#development">Development</a>
</p>

```mermaid
flowchart LR
    P["Tortuga / Stremio"] -- "stream request" --> PL["Plunder"]
    PL -- "torrent streams" --> U["Your addons<br/>(Torrentio, Comet, …)"]
    PL -- "HTTP links" --> P
    S(("BitTorrent swarm")) -- "through gluetun" --> PL
```

## Features

- **Plays torrents in Tortuga**, which only plays HTTP streams, and in Stremio without its streaming server
- **Seek anywhere**: downloads only what the player asks for, with full HTTP Range support
- **Behind your VPN**: joins your existing [gluetun](https://github.com/qdm12/gluetun) container and uses its
  forwarded port
- **A good peer**: uploads while you watch and keeps seeding afterwards, until ratio 1.0 or 24 hours
- **A cache, not a library**: torrent data stays within `CACHE_SIZE` and is cleared on restart
- **Works with your addons**: Torrentio, MediaFusion, Comet, Knightcrawler or any addon returning torrents; debrid
  and other HTTP streams pass through unchanged

## Quick start

Needs Docker with Compose. Make a folder for Plunder and download its settings file:

```sh
mkdir plunder && cd plunder
curl -fsSL https://raw.githubusercontent.com/Exoloom/Plunder/main/.env.example -o .env
```

Fill in `.env`:

| Setting | What to put there |
| --- | --- |
| `BASE_URL` | The address your devices reach the server on, e.g. `http://192.168.1.10:8080`. Not `localhost`. |
| `TOKEN` | A random secret of 16+ characters: `openssl rand -hex 16` |
| `UPSTREAM_ADDONS` | Install URLs of your torrent addons, comma separated, configured **without** debrid |

Then pick how Plunder reaches the internet:

<details open>
<summary><b>With your existing gluetun</b> (recommended)</summary>

Add Plunder's port to your gluetun container and recreate it:

```yaml
ports:
  - 8080:8080   # Plunder; if 8080 is taken, use another port and set PLUNDER_PORT
```

```sh
curl -fsSLO https://raw.githubusercontent.com/Exoloom/Plunder/main/docker-compose.yml
docker compose up -d
```

Your container has another name? Set `GLUETUN_CONTAINER`. After recreating gluetun, run `docker compose up -d` again.

For gluetun's forwarded port (faster starts, more peers), give an API key access to `GET /v1/portforward` in
gluetun's [control server auth](https://github.com/qdm12/gluetun-wiki/blob/main/setup/advanced/control-server.md) and
set `GLUETUN_API_KEY`. Skip this if another torrent client in that gluetun already uses the port.

</details>

<details>
<summary><b>With a new gluetun</b></summary>

Starts gluetun and Plunder together, set up for ProtonVPN over WireGuard with port forwarding. Paste your WireGuard
key into `gluetun.env`; for other providers, edit it following the
[gluetun wiki](https://github.com/qdm12/gluetun-wiki/tree/main/setup/providers).

```sh
curl -fsSLO https://raw.githubusercontent.com/Exoloom/Plunder/main/examples/docker-compose.gluetun.yml
curl -fsSLO https://raw.githubusercontent.com/Exoloom/Plunder/main/examples/gluetun-auth.toml
curl -fsSL https://raw.githubusercontent.com/Exoloom/Plunder/main/examples/gluetun.env.example -o gluetun.env
docker compose -f docker-compose.gluetun.yml up -d
```

</details>

<details>
<summary><b>Without a VPN</b></summary>

Every peer in the swarm sees your IP address.

```sh
curl -fsSLO https://raw.githubusercontent.com/Exoloom/Plunder/main/examples/docker-compose.no-vpn.yml
docker compose -f docker-compose.no-vpn.yml up -d
```

Forward port `42069` (TCP and UDP) on your router for faster starts.

</details>

On Windows PowerShell, type `curl.exe` instead of `curl`. To update later: `docker compose pull && docker compose up -d`
(add `-f` and the file name if you used one).

### Install the addon

Plunder logs its install URL at startup: `BASE_URL/TOKEN/manifest.json`. Keep it private.

- **Tortuga:** Settings → Addons → Install addon, and add a catalog addon such as
  `https://v3-cinemeta.strem.io/manifest.json`
- **Stremio:** paste the URL in the Addons search box

Then remove the original torrent addon, or every stream shows up twice. To watch away from home, put Plunder behind an
HTTPS reverse proxy or Tailscale and set `BASE_URL` to that address.

## Configuration

Everything is set in `.env`. The defaults suit most setups.

<details>
<summary>All settings</summary>

| Variable | Default | Description |
| --- | --- | --- |
| `BASE_URL` | *required* | URL your players use to reach Plunder |
| `TOKEN` | *required* | Secret path segment, 16+ characters |
| `UPSTREAM_ADDONS` | *required* | Comma-separated addon manifest URLs |
| `CACHE_SIZE` | `20GB` | Disk space for torrent data; should exceed your largest file |
| `SEED_RATIO` | `1.0` | Seed after playback until uploaded = ratio × downloaded; `0` turns it off |
| `SEED_TIME` | `24h` | Stop seeding this long after the last stream closed |
| `IDLE_TIMEOUT` | `30m` | Keep a torrent at least this long after playback, for quick resuming |
| `READAHEAD` | `auto` | Data fetched ahead of playback; `auto` grows from 32 MB to about a minute of video |
| `METADATA_TIMEOUT` | `60s` | How long to wait for a torrent's metadata |
| `UPSTREAM_TIMEOUT` | `10s` | Timeout per upstream addon request |
| `PASSTHROUGH_HTTP` | `true` | Return upstream HTTP streams unchanged |
| `UPLOAD` | `true` | Upload to peers; off also turns seeding off |
| `TORRENT_PORT` | `42069` | BitTorrent port when not using gluetun's forwarded port |
| `GLUETUN_API_KEY` | | Use gluetun's forwarded port (see Quick start) |
| `GLUETUN_CONTAINER` | `gluetun` | The gluetun container to join |
| `PLUNDER_PORT` | `8080` | The port Plunder is reached on |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error` |

</details>

## Troubleshooting

Open `BASE_URL` in a browser: it should say "Plunder is running". `BASE_URL/TOKEN/status` lists active torrents, and
`docker compose logs -f plunder` shows each stream with its startup time and stalls.

<details>
<summary>Common problems</summary>

| Symptom | Likely cause |
| --- | --- |
| No streams from Plunder | The upstream addon didn't answer (`upstream stream request failed`); some block VPN addresses |
| Stream fails after a minute | No peers sent the metadata. Pick a stream with more seeders |
| Keeps buffering | The swarm is slower than the video. Prefer seeders over quality; a 60 GB remux needs ~8 MB/s |
| Works on the server only | A firewall blocks the port, or `BASE_URL` points to `localhost` |

</details>

## Development

```sh
go test ./...
docker run --rm -v "$PWD:/src" -w /src golang:1 go test ./...   # without Go installed
docker build -t ghcr.io/exoloom/plunder:latest .                 # compose then runs your build
```

Built on [anacrolix/torrent](https://github.com/anacrolix/torrent) and the
[Stremio addon protocol](https://github.com/Stremio/stremio-addon-sdk/blob/master/docs/protocol.md).

## Legal

Plunder hosts and indexes no content and ships no sources. Only stream content you have the right to access.
