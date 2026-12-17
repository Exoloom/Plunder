<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/brand/logo-dark.svg">
    <img src="docs/brand/logo-light.svg" alt="Plunder" height="72">
  </picture>
</p>

<p align="center">
  <b>Self-hosted torrent streaming for Tortuga and Stremio.</b>
</p>

<p align="center">
  <a href="https://github.com/Exoloom/Plunder/releases"><img src="https://img.shields.io/github/v/release/Exoloom/Plunder" alt="Latest release"></a>
  <a href="https://github.com/Exoloom/Plunder/actions/workflows/ci.yml"><img src="https://github.com/Exoloom/Plunder/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/Exoloom/Plunder" alt="License: GPL-3.0"></a>
</p>

<p align="center">
  <a href="#quick-start">Quick start</a> ·
  <a href="#the-web-ui">Web UI</a> ·
  <a href="#troubleshooting">Troubleshooting</a> ·
  <a href="#development">Development</a>
</p>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/dashboard-dark.png">
  <img src="docs/screenshots/dashboard-light.png" alt="The dashboard: three people streaming, swarm traffic over the last hour, and system health">
</picture>

Plunder is a Stremio addon that sits in front of the torrent addons you already use and turns their streams into plain
HTTP links served from your own machine, behind your VPN. It provides no content of its own.

Think of it as your own debrid service: no subscription, no account rules or filtered library, and you decide who gets
to use it. Starts take a few seconds longer than a debrid cache, because Plunder fetches from the swarm; replays and
second viewers come straight from its own cache.

**Which apps?** [Tortuga](https://usetortuga.app) is a video player for Stremio addons on iPhone, iPad, Apple TV, Mac,
Android, Android TV, Windows and Linux. It only plays HTTP streams, so on its own it can't use torrent addons; with
Plunder it can. [Stremio](https://www.stremio.com) works too, without needing its own streaming server.

```mermaid
flowchart LR
    P["Tortuga / Stremio"] -- "stream request" --> PL["Plunder"]
    PL -- "torrent streams" --> U["Your torrent addons"]
    PL -- "HTTP links" --> P
    S(("BitTorrent swarm")) -- "through gluetun" --> PL
```

## Features

- **Seek anywhere**: downloads only what the player asks for, with full HTTP Range support
- **Share it with friends**: invite links, per-user limits and usage stats, all from the web UI
- **Behind your VPN**: joins your existing [gluetun](https://github.com/qdm12/gluetun) container and uses its
  forwarded port
- **A good peer**: uploads while you watch and keeps seeding afterwards, until ratio 1.5 or 24 hours
- **Works with your addons**: Torrentio, MediaFusion, Comet, Knightcrawler or any addon returning torrents; debrid
  and other HTTP streams pass through unchanged

## Quick start

You need:

- Docker with Compose, on amd64 or arm64
- A VPN in gluetun, ideally with a forwarded port. Plunder also runs without a VPN, see below
- Disk space for the cache: 20 GB by default, changeable later
- Enough upload bandwidth for everyone watching away from home

### 1. Add Plunder to your compose file

Add Plunder to the compose file that runs gluetun, and publish Plunder's port on gluetun:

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

If 8080 is taken inside gluetun, for example by qBittorrent, add `command: ["--listen", ":8090"]` to Plunder and
publish that port instead.

<details>
<summary><b>Port forwarding</b> (faster starts, more peers)</summary>

With `VPN_PORT_FORWARDING=on` in gluetun, Plunder can listen for peers on the forwarded port. Give an API key access
to `GET /v1/portforward` in gluetun's
[control server auth](https://github.com/qdm12/gluetun-wiki/blob/main/setup/advanced/control-server.md), like
[`gluetun-auth.toml`](examples/gluetun-auth.toml). The setup wizard finds gluetun by itself; enter the key there or
under **Settings → Network**.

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

### 2. Run the setup wizard

Open `http://<your-server>:8080/`. The wizard asks for an admin account, the address your devices use to reach Plunder,
your first upstream addon (configured **without** debrid) and the network. There are no environment variables or config
files: everything lives in the web UI and is stored in `/data`.

### 3. Invite people

Each person gets their own private install link. Go to **Users** → **Add user**, enter their name and send them the
invite link Plunder gives you. It works once and expires after 7 days unless you choose otherwise. Opening it and
pressing *Accept invite* shows their install link, an *Install in Stremio* button and a QR code. Someone who loses
their link can get a new invite from their page under **Users**.

- **Tortuga:** Settings → Addons → Install addon → paste the link
- **Stremio:** use the *Install in Stremio* button, or paste the link in the Addons search box

Then remove the original torrent addon from the app, or every stream shows up twice.

### Watching away from home

At home, the install links work as they are. For anyone outside your network, Plunder needs an address they can reach:
put it behind an HTTPS reverse proxy (Caddy, Traefik, Nginx Proxy Manager, …) or reach it over
[Tailscale](https://tailscale.com), then set that address as the **public URL** in **Settings → General**. Do this
before sending invites: anyone who installed the addon with the old address has to install it again.

### Updating

```sh
docker compose pull plunder && docker compose up -d plunder
```

The cache and all settings are kept. What changed in each version is on the
[releases page](https://github.com/Exoloom/Plunder/releases).

## The web UI

| Page | What it does |
| --- | --- |
| Dashboard | Live streams, torrents, traffic, cache use, VPN and upstream health |
| Users | Invites, install links, expiry and per-user limits: streams, bandwidth, data quota, allowed upstreams |
| Presets | Named sets of limits that users inherit and can override |
| Upstreams | Add, test, reorder and disable upstream addons, with their latency and failures |
| Settings | Public URL, cache, seeding, network and gluetun, admin password, backup and restore |
| Stats | Data served and uploaded, streams, start times and stalls over up to 90 days, by user, upstream and title |
| Logs | Recent log lines, filtered by level and component |

<details>
<summary><b>Screenshots</b></summary>
<br>

<table>
<tr>
<td width="50%">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/stats-dark.png">
  <img src="docs/screenshots/stats-light.png" alt="Usage stats over the last 24 hours">
</picture>

<p align="center"><sub>Usage stats</sub></p>
</td>
<td width="50%">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/users-dark.png">
  <img src="docs/screenshots/users-light.png" alt="The users list with presets, data used and last seen">
</picture>

<p align="center"><sub>Users</sub></p>
</td>
</tr>
<tr>
<td width="50%">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/user-dark.png">
  <img src="docs/screenshots/user-light.png" alt="A user's limits, data quota and install link">
</picture>

<p align="center"><sub>One user</sub></p>
</td>
<td width="50%">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/settings-dark.png">
  <img src="docs/screenshots/settings-light.png" alt="The settings page">
</picture>

<p align="center"><sub>Settings</sub></p>
</td>
</tr>
<tr>
<td colspan="2" align="center">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/setup-dark.png">
  <img src="docs/screenshots/setup-light.png" alt="The setup wizard finding gluetun" width="640">
</picture>

<p align="center"><sub>Setup wizard</sub></p>
</td>
</tr>
</table>

</details>

Plunder keeps torrent data within the cache size. The cache is kept when Plunder restarts or is updated; it is only
cleared if Plunder was killed or crashed, because the data can't be trusted then. Settings marked *Restart required*
apply after **Restart now**.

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
go run . --data ./data --listen :8080   # then open http://localhost:8080/
```

No Go installed? Run the same commands in `golang:1` with Docker. Built on
[anacrolix/torrent](https://github.com/anacrolix/torrent) and the
[Stremio addon protocol](https://github.com/Stremio/stremio-addon-sdk/blob/master/docs/protocol.md).

## License

[GPL-3.0](LICENSE) © 2026 Exoloom and Plunder contributors. Plunder hosts and indexes no content; only stream what you
have the right to access.
