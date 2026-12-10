<h1>Plunder</h1>

Self-hosted torrent streaming for [Tortuga](https://usetortuga.app) and [Stremio](https://www.stremio.com). Plunder is a
Stremio addon that sits in front of the torrent addons you already use and turns their streams into plain HTTP links
served from your own machine, behind your VPN. It provides no content of its own.

<p>
  <a href="#quick-start">Quick start</a> ·
  <a href="#people">People</a> ·
  <a href="#dashboard">Dashboard</a> ·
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
- **A good peer**: uploads while you watch and keeps seeding afterwards, until ratio 1.5 or 24 hours
- **A cache, not a library**: torrent data stays within `CACHE_SIZE` and is cleared on restart
- **Works with your addons**: Torrentio, MediaFusion, Comet, Knightcrawler or any addon returning torrents; debrid
  and other HTTP streams pass through unchanged
- **Share it**: everyone gets their own addon URL. Add or remove people without a restart, and see who's watching
  on a read-only dashboard

## Quick start

Add Plunder to the compose file that runs your [gluetun](https://github.com/qdm12/gluetun), and publish Plunder's port
on gluetun:

```yaml
services:
  gluetun:
    # ...your existing gluetun settings...
    ports:
      - 8080:8080 # Plunder

  plunder:
    image: ghcr.io/exoloom/plunder:latest
    container_name: plunder
    network_mode: service:gluetun # container:gluetun if gluetun is in another compose file
    environment:
      - BASE_URL=http://192.168.1.10:8080 # how your devices reach Plunder, not localhost
      - UPSTREAM_ADDONS=https://your-torrent-addon/manifest.json
      - ADMIN_TOKEN=<sign-in secret> # your dashboard password
      - USERS=me:<your addon token> # who can stream, as name:token
    volumes:
      - plunder-data:/data
      - .:/config:ro # lets changes to people apply when you save this file
    restart: unless-stopped

volumes:
  plunder-data:
```

```sh
docker compose up -d
```

Make the secret and each token with `openssl rand -hex 16`. `UPSTREAM_ADDONS` takes the install URLs of the addons whose torrents Plunder serves (Torrentio, MediaFusion, Comet,
Knightcrawler, …), comma separated. Configure them **without** debrid. If 8080 is taken inside gluetun, for example by
qBittorrent, add `- LISTEN_ADDR=:8090` and publish that port instead. Everything else is optional: see
[Configuration](#configuration).

<details>
<summary><b>Port forwarding</b> (faster starts, more peers)</summary>

With `VPN_PORT_FORWARDING=on` in gluetun, Plunder can listen for peers on the forwarded port. Give an API key access
to `GET /v1/portforward` in gluetun's
[control server auth](https://github.com/qdm12/gluetun-wiki/blob/main/setup/advanced/control-server.md) and add to
Plunder's `environment`:

```yaml
      - GLUETUN_CONTROL_URL=http://127.0.0.1:8000
      - GLUETUN_API_KEY=your-gluetun-api-key
```

Skip this if another torrent client in the same gluetun already uses the forwarded port.

</details>

<details>
<summary><b>No gluetun yet</b></summary>

A complete stack for ProtonVPN over WireGuard with port forwarding. For other providers, change gluetun's settings
following the [gluetun wiki](https://github.com/qdm12/gluetun-wiki/tree/main/setup/providers).

```yaml
services:
  gluetun:
    image: qmcgaw/gluetun:v3
    container_name: gluetun
    cap_add:
      - NET_ADMIN
    devices:
      - /dev/net/tun:/dev/net/tun
    environment:
      VPN_SERVICE_PROVIDER: protonvpn
      VPN_TYPE: wireguard
      WIREGUARD_PRIVATE_KEY: your-wireguard-key
      VPN_PORT_FORWARDING: "on"
      PORT_FORWARD_ONLY: "on"
      HTTP_CONTROL_SERVER_AUTH_DEFAULT_ROLE: '{"auth":"apikey","apikey":"your-gluetun-api-key"}'
    ports:
      - 8080:8080 # Plunder
    restart: unless-stopped

  plunder:
    image: ghcr.io/exoloom/plunder:latest
    container_name: plunder
    network_mode: service:gluetun
    depends_on:
      gluetun:
        condition: service_healthy
    environment:
      - BASE_URL=http://192.168.1.10:8080
      - UPSTREAM_ADDONS=https://your-torrent-addon/manifest.json
      - ADMIN_TOKEN=<sign-in secret>
      - USERS=me:<your addon token>
      - GLUETUN_CONTROL_URL=http://127.0.0.1:8000
      - GLUETUN_API_KEY=your-gluetun-api-key # the same value as in gluetun
    volumes:
      - plunder-data:/data
      - .:/config:ro
    restart: unless-stopped

volumes:
  plunder-data:
```

For ProtonVPN, get the key from account.protonvpn.com → Downloads → WireGuard configuration, with **NAT-PMP (Port
Forwarding)** enabled and a P2P server.

</details>

<details>
<summary><b>Without a VPN</b></summary>

Every peer in the swarm sees your IP address. Forward port 42069 (TCP and UDP) on your router for faster starts.

```yaml
services:
  plunder:
    image: ghcr.io/exoloom/plunder:latest
    container_name: plunder
    environment:
      - BASE_URL=http://192.168.1.10:8080
      - UPSTREAM_ADDONS=https://your-torrent-addon/manifest.json
      - ADMIN_TOKEN=<sign-in secret>
      - USERS=me:<your addon token>
    ports:
      - 8080:8080
      - 42069:42069/tcp
      - 42069:42069/udp
    volumes:
      - plunder-data:/data
      - .:/config:ro
    restart: unless-stopped

volumes:
  plunder-data:
```

</details>

To update: `docker compose pull plunder && docker compose up -d plunder`.

### Install the addon

Your addon URL is `BASE_URL/<your addon token>/manifest.json`. The dashboard and the startup log show it too. Keep
it private.

- **Tortuga:** Settings → Addons → Install addon → paste the URL
- **Stremio:** paste the URL in the Addons search box

Then remove the original torrent addon, or every stream shows up twice. To watch away from home, put Plunder behind an
HTTPS reverse proxy or Tailscale and set `BASE_URL` to that address.

## People

Everyone who can stream, you included, is in `USERS` as `name:token`, comma separated. Make each token with
`openssl rand -hex 16`. Someone's addon URL is `BASE_URL/<their token>/manifest.json`, also on the dashboard.

```yaml
      - USERS=me:<your addon token>, Alex:<another token>, Living room TV:<another token>
```

Write `name:token` without a space after the colon, or YAML reads it as something else.

Save the file and the change applies within seconds, without a restart. That's what the `.:/config:ro` volume is
for: Plunder reads its own `environment:` from the compose file. Without it, run `docker compose up -d`, which
restarts Plunder.

New people can install straight away. Removed people lose access at once, including anything they're watching, and
nobody else is interrupted. If someone's URL gets shared, give them a new token: the old URL and its stream links stop
working.

<details>
<summary>Upgrading from 0.1 or 0.2</summary>

- **0.1:** keep your `TOKEN`: it stays your addon URL, shown as `owner`, so nothing needs reinstalling. Add others to
  `USERS`.
- **0.2:** `ADMIN_TOKEN` no longer comes with an addon URL of its own. Put yourself in `USERS` and reinstall with
  that URL. `USERS` written as one `name: token` per line still works.

</details>

## Dashboard

Open `BASE_URL/admin` and sign in with `ADMIN_TOKEN`; leave it out to turn the dashboard off. The dashboard is
read-only and refreshes on its own:

- **Now playing**: who's watching what, how far in, and how fast it's coming in
- **People**: when each person was last active, how much they've streamed, and their addon URL to copy. Someone seen
  from 4 or more networks in a day is flagged, since their URL may have been shared (your LAN and the server itself
  count as one network)
- **Cache and torrents**: disk use against `CACHE_SIZE`, download and upload speeds, and how much of each torrent is
  cached, its peers, its seed ratio against `SEED_RATIO` and how long it's kept
- **Upstream addons**: whether each one loaded

The admin token only ever goes into the sign-in form, never into a URL, so a leaked addon URL can stream but can't
open the dashboard. Scripts can read the same data from
`BASE_URL/admin/status.json` with `Authorization: Bearer <ADMIN_TOKEN>`.

## Configuration

All settings live in the `environment:` of the plunder service in your compose file, one `- KEY=value` each. The defaults suit most setups.
Ready-made files: [`docker-compose.yml`](docker-compose.yml) for an existing gluetun, and [`examples/`](examples).

`USERS`, `ADMIN_TOKEN` and `TOKEN` apply as soon as you save. Anything else applies with `docker compose up -d`,
which restarts Plunder; the dashboard reminds you of saved settings still waiting for it.

<details>
<summary>All settings</summary>

| Variable | Default | Description |
| --- | --- | --- |
| `BASE_URL` | *required* | URL your players use to reach Plunder |
| `UPSTREAM_ADDONS` | *required* | Comma-separated addon manifest URLs |
| `USERS` | *required* | Who can stream, `name:token` comma separated, you included; see [People](#people) |
| `ADMIN_TOKEN` | | Your [dashboard](#dashboard) password, 16+ characters; without it there's no dashboard |
| `CACHE_SIZE` | `20GB` | Disk space for torrent data; should exceed your largest file |
| `SEED_RATIO` | `1.5` | Seed after playback until uploaded = ratio × downloaded; `0` turns it off |
| `SEED_TIME` | `24h` | Stop seeding this long after the last stream closed |
| `IDLE_TIMEOUT` | `30m` | Keep a torrent at least this long after playback, for quick resuming |
| `READAHEAD` | `auto` | Data fetched ahead of playback; `auto` starts at the larger of 2 MiB or two pieces (capped at 512 MiB) and ramps toward roughly a minute of video (target bounded to 32–512 MiB) |
| `METADATA_TIMEOUT` | `60s` | How long to wait for a torrent's metadata |
| `UPSTREAM_TIMEOUT` | `10s` | Timeout per upstream addon request |
| `PASSTHROUGH_HTTP` | `true` | Return upstream HTTP streams unchanged |
| `UPLOAD` | `true` | Upload to peers; off also turns seeding off |
| `TORRENT_PORT` | `42069` | BitTorrent port when not using gluetun's forwarded port |
| `GLUETUN_CONTROL_URL` | | gluetun's control server, `http://127.0.0.1:8000`; turns on port forwarding |
| `GLUETUN_API_KEY` | | API key for gluetun's control server |
| `LISTEN_ADDR` | `:8080` | Plunder's HTTP address inside the container |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error` |

</details>

## Troubleshooting

Open `BASE_URL` in a browser: it should say "Plunder is running". The [dashboard](#dashboard) shows streams and
torrents, and `docker compose logs -f plunder` shows each stream with its startup time and stalls.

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
