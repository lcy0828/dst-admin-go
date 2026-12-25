<p align="center">
  <img src="docs/assets/readme/banner.svg" alt="DST Admin — Don't Starve Together server management" width="100%">
</p>

<p align="center">
  <a href="https://github.com/lcy0828/dst-admin-go/stargazers"><img src="https://img.shields.io/github/stars/lcy0828/dst-admin-go?style=flat&amp;label=Stars&amp;color=e7b76e&amp;labelColor=20362a" alt="GitHub Stars"></a>
  <a href="https://github.com/lcy0828/dst-admin-go/forks"><img src="https://img.shields.io/github/forks/lcy0828/dst-admin-go?style=flat&amp;label=Forks&amp;color=8ac496&amp;labelColor=20362a" alt="GitHub Forks"></a>
  <a href="https://github.com/lcy0828/dst-admin-go/actions/workflows/ci.yml"><img src="https://github.com/lcy0828/dst-admin-go/actions/workflows/ci.yml/badge.svg?branch=master&amp;event=push" alt="CI"></a>
  <a href="https://github.com/lcy0828/dst-admin-go/actions/workflows/package.yml"><img src="https://github.com/lcy0828/dst-admin-go/actions/workflows/package.yml/badge.svg?branch=master&amp;event=push" alt="Package"></a>
  <a href="#community"><img src="https://img.shields.io/badge/QQ-1132317728-8ac496?style=flat&amp;labelColor=20362a" alt="QQ community group: 1132317728"></a>
</p>

<p align="center"><strong>From your first server to your next adventure.</strong></p>
<p align="center">
  Manage Don't Starve Together worlds, mods, players, and saves in your browser.<br>
  Start on one machine. Connect more with Agents when you need them.
</p>

<p align="center">
  <a href="README.md">简体中文</a> · <strong>English</strong>
</p>
<p align="center">
  <a href="#docker-quick-start">Quick start</a> ·
  <a href="#supported-platforms">Platforms</a> ·
  <a href="#screenshots">Screenshots</a> ·
  <a href="#animated-demos">Animated demos</a> ·
  <a href="docs/startup-guide.en.md">Deployment guide</a> ·
  <a href="docs/luajit-installation.en.md">LuaJIT2</a> ·
  <a href="https://github.com/lcy0828/dst-admin-go/issues">Report an issue</a>
</p>

<p align="center">
  <a href="docs/assets/readme/dashboard.en.webp"><img src="docs/assets/readme/dashboard.en.webp" alt="Service overview: Master and Caves status, seasons, online players, and backup controls" width="100%"></a>
  <br><sub>Current application UI · Demo data · Click to enlarge</sub>
</p>

## Everything you need to run your worlds

| Getting started | Day-to-day management |
| --- | --- |
| **Install the game and LuaJIT2**<br>Install or update the server from the panel, or connect an existing installation. | **Manage rooms and worlds**<br>Create rooms, start or stop Master and Caves, and monitor their status. |
| **Configure worlds and mods**<br>Edit room and world settings. Update mods, save presets and restore settings. | **Back up and restore saves**<br>Create backups, import existing saves, and restore your worlds when needed. |
| **Connect remote machines**<br>Manage other hosts through Agents and check each node's installations and resources. | **See what's happening**<br>Check players, seasons, logs, and chat. Run commands from the console. |
| **Connect AI**<br>Use the browser assistant or connect external AI through MCP and OpenAPI. | **Investigate and operate with AI**<br>Check runtime state and manage mods, backups, automation and server settings. |

Images and native packages include the web UI. Chinese is the default, with English, color presets, and dark mode available. Animated weather is enabled by default and follows in-game seasons, time of day, and precipitation. You can turn it off or preview it manually.

## Supported platforms

Access the web UI from a modern browser on Windows, macOS, or Linux. The table below describes the **machines hosting the Controller / Agent and running the game**.

| OS / architecture | Controller / Agent installation | Run DST locally |
| --- | --- | --- |
| **Linux x86_64 (amd64)** | **Recommended**: Docker or the `linux-amd64` native package | Supported, with game installation and updates from the panel |
| **macOS Apple Silicon (arm64)** | `darwin-arm64` native package | Supported; requires Steam game files, tmux, and Rosetta 2. Update the game through Steam |
| macOS Intel (x86_64) | Prebuilt `darwin-amd64` Agent; build the Controller from source | Uses Steam game files and tmux |
| Windows x86_64 | Prebuilt `windows-amd64` Agent; native Controller deployment is not supported | Managing native Windows game processes is not supported |
| Linux ARM64 | Prebuilt `linux-arm64` Agent; build the Controller from source | DST has no native Linux ARM server build |

[Releases](https://github.com/lcy0828/dst-admin-go/releases/latest) provide full native packages for Linux x86_64 and macOS Apple Silicon, plus standalone Agent packages for all five platforms above with [online updates](docs/deployment-and-rollback.en.md#standalone-agent-online-updates). All four Docker images target `linux/amd64`; on Apple Silicon, prefer [native macOS deployment](docs/startup-guide.en.md#macos-local-deployment). Windows game nodes can deploy in a Linux x86_64 virtual machine; WSL2 / Docker Desktop are not covered by release validation.

**LuaJIT2 installation from the panel** currently supports 64-bit DST on Linux x86_64, running natively or in the standard All-in-One container. It is not available for macOS, Windows, Linux ARM, or separate shard containers. See the [LuaJIT2 guide](docs/luajit-installation.en.md).

LuaJIT2 comes from [fesily/DontStarveLuaJIT2](https://github.com/fesily/DontStarveLuaJIT2), created by [fesily](https://github.com/fesily). This project provides installation and version management; its bundled compatibility build is also based on that upstream project. See the original repository for documentation and licensing.

## Screenshots

Actual application screens with demo data. Click an image to enlarge.

<table>
  <tr>
    <td width="50%" valign="top"><strong>Browse the Workshop</strong><br><a href="docs/assets/readme/workshop.en.webp"><img src="docs/assets/readme/workshop.en.webp" alt="Browse the Workshop" width="100%"></a><br><sub>Explore mod artwork and descriptions, download mods, and add them to a room.</sub></td>
    <td width="50%" valign="top"><strong>Room and world mods</strong><br><a href="docs/assets/readme/mods.en.webp"><img src="docs/assets/readme/mods.en.webp" alt="Room and world mods" width="100%"></a><br><sub>Check versions and enabled worlds, with shared or per-world configuration.</sub></td>
  </tr>
  <tr>
    <td width="50%" valign="top"><strong>Game server management</strong><br><a href="docs/assets/readme/game.en.webp"><img src="docs/assets/readme/game.en.webp" alt="Game server management" width="100%"></a><br><sub>Check installations, update the game, or connect an existing server.</sub></td>
    <td width="50%" valign="top"><strong>LuaJIT2 installation</strong><br><a href="docs/assets/readme/luajit.en.webp"><img src="docs/assets/readme/luajit.en.webp" alt="LuaJIT2 installation" width="100%"></a><br><sub>Choose a version, check upstream releases, or import a package.</sub></td>
  </tr>
  <tr>
    <td width="50%" valign="top"><strong>Create an administrator</strong><br><a href="docs/assets/readme/setup.en.webp"><img src="docs/assets/readme/setup.en.webp" alt="Create an administrator" width="100%"></a><br><sub>Create your administrator account on first launch.</sub></td>
    <td width="50%" valign="top"><strong>Color themes and dark mode</strong><br><a href="docs/assets/readme/themes.en.webp"><img src="docs/assets/readme/themes.en.webp" alt="Color themes and dark mode" width="100%"></a><br><sub>Choose light or dark mode, a color preset, or your own theme color.</sub></td>
  </tr>
  <tr>
    <td width="50%" valign="top"><strong>Save backups and restore</strong><br><a href="docs/assets/readme/backups.en.webp"><img src="docs/assets/readme/backups.en.webp" alt="Save backups and restore" width="100%"></a><br><sub>Browse room backups, restore a world, or import saves.</sub></td>
    <td width="50%" valign="top"><strong>Player management</strong><br><a href="docs/assets/readme/players.en.webp"><img src="docs/assets/readme/players.en.webp" alt="Player management" width="100%"></a><br><sub>View characters, player presence, play history, and <a href="docs/player-inventory.md#english">inventories</a>.</sub></td>
  </tr>
</table>

Mod names and artwork come from their Steam Workshop pages. See [image credits](docs/assets/readme/CREDITS.md).

## Animated demos

Recorded in the current UI using demo task and version data.

<details open>
<summary><strong>Update mods and restart worlds</strong></summary>

Confirm the update → download mods → follow Master / Caves restart progress → worlds return to running.

<p align="center">
  <a href="docs/assets/readme/mod-update.en.webp"><img src="docs/assets/readme/mod-update.en.webp" alt="Update mods and restart worlds" width="100%"></a>
</p>

</details>

<details open>
<summary><strong>Theme switching and animated weather</strong></summary>

Switch to dark mode and preview seasonal lighting, time of day, rain, and snow. Adjust intensity, pause, or end the preview.

<p align="center">
  <a href="docs/assets/readme/weather.en.webp"><img src="docs/assets/readme/weather.en.webp" alt="Theme switching and animated weather" width="100%"></a>
</p>

</details>

## Docker quick start

Run the panel and game together on one machine. Recommended: **Linux x86_64 · 2 CPU cores / 4 GB RAM or more · 20 GB free disk space**.

If Docker is not installed, run the appropriate command below as root in Bash to install Docker and Compose. Skip this step for an existing installation, or follow the [Docker installation guide](https://docs.docker.com/engine/install/).

**Mainland China (Alibaba Cloud package mirror):**

```bash
bash <(curl -Ls https://get.docker.com) --mirror Aliyun
```

**Other regions (official package repository):**

```bash
bash <(curl -Ls https://get.docker.com)
```

Then start the panel:

```bash
mkdir -p /opt/dst
cd /opt/dst
curl -fL https://raw.githubusercontent.com/lcy0828/dst-admin-go/master/deploy/docker/compose.all-in-one.yaml -o compose.yaml
docker compose up -d
```

If GitHub downloads are unavailable, prefix the download URL with `https://ghfast.top/` ([GHFast proxy download](https://ghfast.top/https://raw.githubusercontent.com/lcy0828/dst-admin-go/master/deploy/docker/compose.all-in-one.yaml)).

The default is the **Alibaba Cloud registry**. No repository clone or `.env` is required. Outside mainland China, change `image` in `compose.yaml` to `lcy0828/dst-admin-go:latest` to use Docker Hub. Edit ports and the data mount directly in the same file.

Open **`http://SERVER_IP:8080`** and follow the setup wizard:

**Create an administrator → Install or connect the game → Add a [Klei Token](https://accounts.klei.com/account/game/servers?game=DontStarveTogether) → Create a room or import saves → Start your worlds**

> Data lives in `/opt/dst`: `saves/` holds game saves; `control/` holds configuration and the database. Official releases with online update support update the Controller and embedded UI under **System settings → Software updates**, and each Agent under **Machine details → Diagnostics**. Routine updates need no new image; running rooms continue. To first install this feature or update system dependencies, preserve the data mounts and run `docker compose pull && docker compose up -d`. See [online updates and rollback](docs/deployment-and-rollback.en.md#online-updates).

<details>
<summary><strong>Which ports should I open?</strong></summary>

Allow the ports you use through the host firewall and cloud security group. Default mappings:

| Purpose | Ports |
| --- | --- |
| Web UI | `8080/tcp` |
| Player connections | `10999-11020/udp` |
| Steam communication | `8766-8790/udp`, `27016-27040/udp` |

</details>

## Choose your deployment

| Your setup | Deployment |
| --- | --- |
| One machine for everything | **All-in-One**, using the steps above |
| Run binaries directly | [Native installation](docs/startup-guide.en.md) · [Download packages](https://github.com/lcy0828/dst-admin-go/releases/latest) |
| Manage more machines | [Connect a remote Agent](docs/startup-guide.en.md#connect-a-remote-agent) |
| Separate the panel and games | [Deployment profiles](docs/deployment-profiles.en.md) |

<details>
<summary><strong>Available Docker images, including Agent</strong></summary>

Use `latest` for stable releases or pin a `vX.Y.Z` version. All four services share [`lcy0828/dst-admin-go`](https://hub.docker.com/r/lcy0828/dst-admin-go) on Docker Hub and `registry.cn-hangzhou.aliyuncs.com/dstadmin/dst-admin-go` on Alibaba Cloud.

| Purpose | GHCR image suffix | Docker Hub / Alibaba Cloud tag |
| --- | --- | --- |
| Web UI, Controller, and local games | `all-in-one:latest` | `latest` |
| Web UI and Controller | `control-plane:latest` | `controller-latest` |
| Remote container Runtime management | `agent:latest` | `agent-latest` |
| Separate world runtime | `dst-runtime:latest` | `runtime-latest` |

Alibaba Cloud is recommended in mainland China and Docker Hub elsewhere. GHCR also remains available under `ghcr.io/lcy0828/dst-admin-go/`. Pin an Agent release with a tag such as `agent-v1.0.0`. `preview` is for testing. See [mirror configuration](docs/deployment-and-rollback.en.md#github-actions).

For remote machines running native game processes, use the native Agent package. See the [Agent setup guide](docs/startup-guide.en.md#connect-a-remote-agent).

</details>

## Explore further

- [Automatic maintenance](docs/automation.en.md#unattended-updates) · Set up unattended game and mod updates, shutdown notices and review recent outcomes.
- [QQ player self-service](docs/player-self-service.en.md) · Verify in game, check private inventories, apply for whitelist access and subscribe to alerts.
- [Members and permissions](docs/team-permissions.en.md) · Assign rooms, limit bot actions and review operation history.
- **AI control and troubleshooting**: [Browser assistant and MCP](docs/ai-assistant.en.md)

- **Mod management** · [Restore settings, share presets and upload mod files](docs/mod-management.en.md) · [Check for conflicts on a copy](docs/mod-diagnostics.en.md)
- **Run and maintain**: [Room checks and invitations](docs/room-readiness.en.md) · [Game server installation](docs/game-installation-management.en.md) · [LuaJIT2 installation](docs/luajit-installation.en.md) · [Workshop networking](docs/workshop-network.en.md) · [Game and mod analysis](docs/mod-diagnostics.en.md) · [Upgrades and rollback](docs/deployment-and-rollback.en.md) · [Game workbench](docs/game-workbench.en.md) · [Player activity and recording settings](docs/player-activity.en.md) · [Email and Webhook notifications](docs/notifications.en.md)
- **Contribute**: [Development guide](docs/development.en.md) · [Frontend source](https://github.com/lcy0828/dst-admin-vue) · [Issue tracker](https://github.com/lcy0828/dst-admin-go/issues)

## Community

**QQ group: 1132317728**. Discuss deployment, share server management tips, and offer feedback. Search for the group number in QQ to request to join.

You can also submit bug reports and feature requests through [GitHub Issues](https://github.com/lcy0828/dst-admin-go/issues) to track their progress.

## Star history

<p align="center">
  <a href="https://www.star-history.com/?repos=lcy0828%2Fdst-admin-go&amp;type=date">
    <picture>
      <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/svg?repos=lcy0828/dst-admin-go&amp;type=Date&amp;theme=dark">
      <img src="https://api.star-history.com/svg?repos=lcy0828/dst-admin-go&amp;type=Date" alt="GitHub Stars over time" width="100%">
    </picture>
  </a>
</p>
