<h1>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/brand/logo-dark.svg">
    <img src="docs/brand/logo-light.svg" alt="Plunder" height="72">
  </picture>
</h1>

Self-hosted torrent streaming for [Tortuga](https://usetortuga.app) and [Stremio](https://www.stremio.com). Plunder is a
Stremio addon that sits in front of the torrent addons you already use and turns their streams into plain HTTP links
served from your own machine, behind your VPN. It provides no content of its own.

<p>
  <a href="#quick-start">Quick start</a> ·
  <a href="#the-web-ui">Web UI</a> ·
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
- **Share it with friends**: invite links, per-user limits and usage stats, all from the web UI
- **Behind your VPN**: joins your existing [gluetun](https://github.com/qdm12/gluetun) container and uses its
  forwarded port
- **A good peer**: uploads while you watch and keeps seeding afterwards, until ratio 1.5 or 24 hours
- **A cache, not a library**: torrent data stays within the cache size you set, and is kept across restarts and
  updates, so a replay or a second viewer starts right away
- **Works with your addons**: Torrentio, MediaFusion, Comet, Knightcrawler or any addon returning torrents; debrid
  and other HTTP streams pass through unchanged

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
    volumes:
      - plunder-data:/data
    restart: unless-stopped

volumes:
  plunder-data:
```

```sh
docker compose up -d
```

Open `http://<your-server>:8080/` and the setup wizard walks you through the admin account, the URL your devices use
to reach Plunder, your first upstream addon (Torrentio, MediaFusion, Comet, Knightcrawler, …, configured **without**
debrid) and the network. There are no environment variables or config files: everything lives in the web UI and is
stored in `/data`.

If 8080 is taken inside gluetun, for example by qBittorrent, add `command: ["--listen", ":8090"]` to Plunder and
publish that port instead.

<details>
<summary><b>Port forwarding</b> (faster starts, more peers)</summary>

With `VPN_PORT_FORWARDING=on` in gluetun, Plunder can listen for peers on the forwarded port. Give an API key access
to `GET /v1/portforward` in gluetun's
[control server auth](https://github.com/qdm12/gluetun-wiki/blob/main/setup/advanced/control-server.md), like
[`gluetun-auth.toml`](examples/gluetun-auth.toml). The setup wizard finds gluetun by itself; enter the key there or
under **Settings → Seeding & network**.

Plunder never waits for the port: it streams right away and switches to the forwarded port once gluetun has one, as
soon as nothing is playing. If your VPN provider doesn't hand out a port within a few minutes, the dashboard says so:
restarting gluetun usually gets one (`docker restart gluetun plunder`; Plunder shares gluetun's network, so it
restarts too).

Skip this if another torrent client in the same gluetun already uses the forwarded port.

</details>

<details>
<summary><b>No gluetun yet</b></summary>

[`examples/docker-compose.gluetun.yml`](examples/docker-compose.gluetun.yml) runs both, set up for ProtonVPN over
WireGuard with port forwarding. Put [`gluetun.env.example`](examples/gluetun.env.example) next to it as `gluetun.env`
with your WireGuard key, keep [`gluetun-auth.toml`](examples/gluetun-auth.toml) beside it, and run
`docker compose -f docker-compose.gluetun.yml up -d`. The setup wizard finds gluetun by itself; no API key is
needed. For other providers, change gluetun's settings following the
[gluetun wiki](https://github.com/qdm12/gluetun-wiki/tree/main/setup/providers).

For ProtonVPN, get the key from account.protonvpn.com → Downloads → WireGuard configuration, with **NAT-PMP (Port
Forwarding)** enabled and a P2P server.

</details>

<details>
<summary><b>Without a VPN</b></summary>

Every peer in the swarm sees your IP address. Use
[`examples/docker-compose.no-vpn.yml`](examples/docker-compose.no-vpn.yml) and forward port 42069 (TCP and UDP) on your
router for faster starts.

</details>

To update: `docker compose pull plunder && docker compose up -d plunder`. What changed in each version is on the
[releases page](https://github.com/Exoloom/Plunder/releases).

### Install the addon

Each person gets their own private install link. Go to **Users** → **Add user**, enter their name and send them the
invite link Plunder gives you. The link works once (and expires after 7 days unless you choose otherwise): opening it
and pressing *Accept invite* shows their install link, an *Install in Stremio* button and a QR code. Someone who loses
their link can get a new invite link from their page under **Users**.

- **Tortuga:** Settings → Addons → Install addon → paste the link
- **Stremio:** use the *Install in Stremio* button, or paste the link in the Addons search box

Then remove the original torrent addon, or every stream shows up twice. To watch away from home, put Plunder behind an
HTTPS reverse proxy or Tailscale and set the public URL in **Settings** to that address.

## The web UI

| Page | What it does |
| --- | --- |
| Dashboard | Live streams (kill one), torrents (evict, clear cache), download/upload/serving rates, cache use, VPN and upstream health |
| Users | Add people and send them a single-use invite link; install links, expiry, disable, and per-user limits: concurrent streams and torrents, bandwidth, data quota per day/week/month, allowed upstreams |
| Presets | Named limit templates; users inherit their preset and can override any limit |
| Upstreams | Add, test, reorder and disable upstream addons; request counts, failures and latency |
| Settings | Public URL, cache size, readahead, timeouts, seeding (ratio 1.5 / 24 h by default), torrent port, gluetun, history retention, admin password and sessions, backup and restore |
| Stats | Served and uploaded data, concurrent streams, start times and stalls over 24 h / 7 d / 30 d, by user, upstream and title |
| Logs | Recent log lines, filtered by level and component |

Plunder keeps torrent data within the cache size. The cache is kept when Plunder restarts or is updated; it is only
cleared if Plunder was killed or crashed, because the data can't be trusted then. Settings marked *restart* (upload,
torrent port, gluetun) apply after **Restart now**.

**Settings → Backup** downloads the settings, users, presets and upstreams as one file, and restores such a file on
this server or, once it is set up, on a new one; everyone's install link stays the same. The file holds those links and
the gluetun key, so keep it private. The admin login, history and cache are not in it.

Forgot the admin password? `docker exec -it plunder /plunder set-password`.

## Troubleshooting

The dashboard shows each stream with its start time and stalls, and **Logs** shows what the upstreams and the torrent
engine are doing.

<details>
<summary>Common problems</summary>

| Symptom | Likely cause |
| --- | --- |
| No streams from Plunder | The upstream addon didn't answer: check **Upstreams**; some addons block VPN addresses |
| A stream says the quota is used up or access expired | The user's limits in **Users** |
| Stream fails after a minute | No peers sent the metadata. Pick a stream with more seeders |
| Keeps buffering | The swarm is slower than the video. Prefer seeders over quality; a 60 GB remux needs ~8 MB/s |
| Works on the server only | A firewall blocks the port, or the public URL points to `localhost` |

</details>

## Development

```sh
go test ./...
go run . --data ./data --listen :8080                       # then open http://localhost:8080/
docker run --rm -v "$PWD:/src" -w /src golang:1 go test ./...   # without Go installed
docker build -t ghcr.io/exoloom/plunder:latest .                 # compose then runs your build
```

Built on [anacrolix/torrent](https://github.com/anacrolix/torrent) and the
[Stremio addon protocol](https://github.com/Stremio/stremio-addon-sdk/blob/master/docs/protocol.md).

## Legal

Plunder hosts and indexes no content and ships no sources. Only stream content you have the right to access.

## License

Plunder is free software under the [GNU General Public License, version 3](LICENSE). You can use, change and share it.
Anything you share that is built on it must come under the same license, with its source code. It comes with no
warranty.

Copyright © 2026 Exoloom and Plunder contributors.
