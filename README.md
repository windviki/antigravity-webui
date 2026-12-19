# Antigravity WebUI

A minimal, zero-dependency, pure passthrough local launcher and reverse proxy for **Google Antigravity's official WebUI** on Linux (`x86_64` and `arm64` / `aarch64`, including headless servers and Android Linux chroots).

## Why?

Google's official Antigravity Remote Control routes browser traffic through `antigravity.google.com` cloud relays even when accessing your own local or LAN machine.

**Antigravity WebUI** runs Google's unmodified official `language_server --standalone` binary directly on your machine and exposes its built-in official WebUI over a direct local/LAN HTTP + WebSocket reverse proxy:

* **100% Official Unmodified Core & UI**: Downloads the official `language_server` binary directly from Google's public release bucket (`storage.googleapis.com/antigravity-public/...`). Zero JS/CSS/RPC/WebSocket patching when served at the site root — only swaps the placeholder 🎁 `<link rel="icon">` tag in HTML SPA routes for Google's official Antigravity favicon and Web App Manifest. (With `--base-path` set, URLs are additionally relocated under that prefix, and with `--cli-conversations` the sidebar also lists the CLI's conversations; see [This Fork](#this-fork).)
* **Direct Local / LAN Access (Zero Cloud Relay)**: No round-trips through US relay servers; connect directly to `http://127.0.0.1:3103` or your LAN IP.
* **Zero External Go Dependencies**: Built entirely with the Go standard library (`net/http/httputil`, `embed`, `crypto/*`).
* **Version-Pinned by Default, Update on Demand**: Keeps your downloaded `language_server` version stable until you explicitly choose to check or pull updates.
* **Standalone**: Does not depend on `agy` CLI or a desktop Electron environment.

## This Fork

Fork of [AcidGr/antigravity-webui](https://github.com/AcidGr/antigravity-webui) with additions for using the WebUI next to an Antigravity CLI and behind a path-based reverse proxy:

* **`--base-path` / `BASE_PATH`** — serve the WebUI under a sub-path such as code-server's `/proxy/<port>/`.
* **`--cli-conversations` / `CLI_CONVERSATIONS`** — list and open the conversations of an installed Antigravity CLI in the WebUI, by mirroring them into the WebUI's data directory.
* **Default port `3103`** (upstream: `20307`), so the code-server path is `/proxy/3103/`.
* **`agy-webui-service.sh`** — a service controller for machines without systemd, plus `.env.example`.
* **`--ui-locale` / `UI_LOCALE`** — serve the official WebUI in another language such as `zh-CN`, without modifying the app bundle (see [Chinese UI](#chinese-ui-and-other-ui-locales)).
* **`language_server` 2.42 transport compatibility** — 2.42 serves the embedded WebUI over HTTP instead of the earlier self-signed HTTPS server; the proxy probes both schemes and follows whichever the binary offers.

### Chinese UI (and other UI locales)

The official `language_server` already ships its WebUI translations (`i18n/zh-CN.json`, etc.) and a native `--locale` flag. Set `UI_LOCALE=zh-CN` in `.env` (or pass `--ui-locale zh-CN`):

```bash
UI_LOCALE=zh-CN ./agy-webui-service.sh restart
./agy-webui-service.sh check     # also verifies locale + i18n boot script
```

The launcher-level script is the non-invasive equivalent of the desktop app's
developer-mode + `app_storage.json` + CDP approach: the proxy passes
`--locale` to the official binary and injects a tiny boot script that sets
`window.__APP_CONFIG__.devMode=true` and the `enable-i18n` developer flag
override in the browser's `localStorage`. The signed app, `app.asar`, the web
bundle and the `language_server` binary are never patched. This works with both
the HTTPS WebUI of `language_server` 2.41 and earlier and the HTTP WebUI
introduced in 2.42; the proxy probes both schemes.

To restore the default English UI, set `UI_LOCALE=` (or remove the line) in
`.env` and run `./agy-webui-service.sh restart`, then refresh the page. The
one-time `localStorage` override can optionally be cleared with
`localStorage.removeItem("jetski.developer.customFlagOverrides")` in the
browser console (without developer mode it is ignored anyway).

### Behind code-server (or any path-based reverse proxy)

The official WebUI addresses everything from the site root, so behind a path-based proxy it needs `BASE_PATH`:

```bash
cp .env.example .env           # PORT=3103, HOST=127.0.0.1, BASE_PATH=/proxy/3103
./start.sh update              # first run: download bin/language_server
./agy-webui-service.sh start
./agy-webui-service.sh check   # verifies the HTML/JS that is actually served
```

Open `https://<code-server-host>/proxy/3103/`.

* With a base path the WebUI is only reachable **through the proxy**: code-server strips `/proxy/3103` before forwarding, and the relocated assets do not load from the direct root URL.
* After `agy-web update`, run `check` again. It fails — and the proxy logs a `WARN` — if Google changed the bundle so that a patch anchor is gone.
* `start` reuses the login of an installed **Antigravity CLI**: when `~/.gemini/jetski-standalone-oauth-token` (where the standalone `language_server` keeps its credentials) does not exist yet, it is seeded from `~/.gemini/antigravity-cli/antigravity-oauth-token`, which has the same format. The CLI's file is only read; each side refreshes its own copy afterwards.

### CLI conversations in the WebUI

This is the IDE's **hub** WebUI: it has its own `language_server` and data directory (`~/.gemini/antigravity`), separate from the Antigravity CLI's (`~/.gemini/antigravity-cli`). Out of the box the CLI's conversations do not show up here:

* the hub does notice their summaries, but the WebUI keeps conversations that come from another app out of its sidebar (they only turn up in the `@` mention search, labelled "from CLI");
* the hub only loads a conversation's content from its own data directory, so opening one ends in "data not found".

`--cli-conversations` (or `CLI_CONVERSATIONS=1` in `.env`, which is what `agy-webui-service.sh` uses by default) makes them show up and open:

* **Mirror.** `scripts/mirror-cli-conversations.py` copies every CLI conversation into `~/.gemini/antigravity/conversations`: before `language_server` starts, and then every `--cli-sync-interval` (60 s). Each copy is a consistent SQLite snapshot — also of a conversation a CLI session is still writing to — installed by an atomic rename. The CLI directory is only read.
* **Sidebar.** A third bundle patch adds the CLI source to the list of sources the WebUI treats as its own.
* **Refresh.** The hub loads a conversation into memory the first time it is opened and never reads the file again. When the mirror replaces a copy the WebUI had already loaded, the proxy restarts `language_server` once nobody is using the WebUI — no visible page for 90 s, or no typing for 5 minutes, and no turn in progress — and at most every 3 minutes. Open pages reload themselves.

The copies are copies:

* A CLI conversation continued from the WebUI does not continue in the CLI: those turns exist only in the WebUI's copy, which is then kept and **stops following the CLI** (the proxy logs it as a conflict). Continue CLI conversations in the CLI, or start a new conversation in the WebUI.
* A conversation deleted in the CLI disappears from the WebUI as well, unless it was continued there.
* The WebUI shows a CLI conversation as of the last mirror run, not live.
* Pointing the hub at the CLI's data directory instead (`--app-data-dir antigravity-cli`) does not help: the two engines overwrite each other's `builtin/` skills and `bin/agentapi`, and the sidebar stays empty.

`./agy-webui-service.sh sync` mirrors once right away; `check` also verifies the patch.

---

## Requirements

* Linux (`x86_64` / `amd64` or `aarch64` / `arm64`)
* Go `1.22+` (for building the lightweight proxy binary)
* `curl`, `tar`, `python3` (for downloading/extracting the official `language_server` archive)

---

## Quick Start

```bash
git clone https://github.com/windviki/antigravity-webui.git
cd antigravity-webui
./start.sh
```

On first run, `start.sh` automatically:
1. Downloads the latest official `Antigravity` tarball for your CPU architecture (`linux-arm` or `linux-x64`) and extracts `bin/language_server`;
2. Compiles `antigravity-webui` from `main.go`;
3. Opens the interactive English launcher menu.

### Optional: Install Global `agy-web` Command in `PATH`

```bash
mkdir -p ~/.local/bin
ln -sf "$(pwd)/start.sh" ~/.local/bin/agy-web
```

Ensure `~/.local/bin` is in your `PATH`, then run `agy-web` from any directory.

---

## Commands Reference

### 1. Interactive Launcher Menu (`./start.sh` or `agy-web`)

Running without arguments opens a 3-option interactive menu:

```text
========================================
  Antigravity WebUI Launcher
========================================
  Local version : 2.37.0
  Listen target : http://0.0.0.0:3103
  Service state : Stopped
----------------------------------------
  1) Start service (Foreground / Background)
  2) Check for remote updates
  3) Cancel / Exit
----------------------------------------
```

* **`1) Start service`**: Choose **Foreground** (logs attached to terminal, `Ctrl+C` to stop) or **Background** (daemonized via `nohup`, logs saved to `.runtime/webui.log`). If already running in background, offers restart foreground, restart background, or stop.
* **`2) Check for remote updates`**: Queries Google's official release feed, compares against local `bin/version.txt`, and prompts before downloading/updating.
* **`3) Cancel / Exit`**: Exits immediately without starting or modifying anything.

### 2. Direct Launcher Subcommands

Skip the interactive menu with subcommands:

| Command | Description |
| :--- | :--- |
| `agy-web` (or `./start.sh`) | Open the interactive launcher menu |
| `agy-web fg` | Start the service directly in the foreground (`Ctrl+C` to stop) |
| `agy-web bg` | Start the service in the background and wait until port `3103` responds |
| `agy-web status` | Show local `language_server` version, listen target, PID, and log path |
| `agy-web stop` | Gracefully stop the background proxy and its `language_server` child process |
| `agy-web check` | Check Google's official release feed without downloading |
| `agy-web update` | Download and install the latest official `language_server` (backs up previous binary to `bin/language_server.bak`) |
| `agy-web update --force` | Force re-download even if local version already matches remote |
| `agy-web --help` | Print launcher usage |

### 3. Direct Proxy Binary Flags (`./antigravity-webui`)

You can pass flags after `fg` / `bg` (e.g., `agy-web bg --port 9000`) or configure via environment variables (or a gitignored `.env` / `.runtime/.env` file loaded automatically by `start.sh`):

| Environment Variable | CLI Flag | Default | Description |
| :--- | :--- | :--- | :--- |
| `PORT` | `--port` | `3103` | Local HTTP port to listen on |
| `HOST` | `--bind` | `0.0.0.0` | Bind address(es): single IP, comma-separated list, `127.0.0.1` (localhost-only), or `tailscale` (auto-binds `127.0.0.1` + detected Tailscale interface without exposing LAN) |
| `AGY_WEBUI_PASSWORD` | `--password` | *(empty)* | Optional HTTP Basic Auth password (recommended if exposing on LAN) |
| `BASE_PATH` | `--base-path` | *(empty)* | URL path prefix when the WebUI is served behind a reverse proxy on a sub-path (e.g. code-server's `/proxy/3103`). Rewrites HTML/CSS/headers and patches the two base-path helpers in the main bundle; empty = served at the site root, unmodified |
| `AGY_APP_DATA_DIR` | `--app-data-dir` | `antigravity` | Data directory name under `~/.gemini/` (`antigravity` by default) |
| `AGY_CLI_CONVERSATIONS` | `--cli-conversations` | off | List and open the conversations of an installed Antigravity CLI in the WebUI by mirroring them into the WebUI's data directory (see [CLI conversations](#cli-conversations-in-the-webui)) |
| `AGY_CLI_SYNC_INTERVAL` | `--cli-sync-interval` | `60s` | How often those conversations are mirrored; a plain number in the environment variable is seconds |
| `UI_LOCALE` (or `AGY_UI_LOCALE`) | `--ui-locale` | *(empty)* | UI locale passed to the official `language_server` as `--locale` (IETF BCP 47, e.g. `zh-CN`); empty follows the browser. Also injects the launcher-level `enable-i18n` boot script; see [Chinese UI](#chinese-ui-and-other-ui-locales). The language_server binary must contain `i18n/<locale>.json` |
| `LS_BIN` | `--ls-bin` | `./bin/language_server` | Path to the official `language_server` binary |
| `IDE_VERSION` | `--ide-version` | *(from `bin/version.txt`)* | Version string reported to `language_server` |
| `AGY_API_SERVER_URL` | — | `https://generativelanguage.googleapis.com` | Upstream Google API server URL |
| `AGY_CLOUD_CODE_ENDPOINT` | — | `https://daily-cloudcode-pa.googleapis.com` | Upstream Google CloudCode endpoint |

### 4. Utility Scripts (`scripts/`)

| Script | Description |
| :--- | :--- |
| `./scripts/update-ls.sh [--check] [--force]` | Check or download the latest official Google `language_server` binary for `linux-arm` / `linux-x64` |
| `./scripts/mirror-cli-conversations.py [--dry-run] [--json]` | Copy the conversations of an Antigravity CLI into the WebUI's data directory so the WebUI can open them; what `--cli-conversations` runs on its own. `test_mirror_cli_conversations.py` next to it is its test suite |
| `./scripts/fix-migrated-summaries.sh [--dry-run]` | Utility for users who manually copied conversations from `~/.gemini/antigravity-cli` into `~/.gemini/antigravity`: strips `CORTEX_TRAJECTORY_SOURCE_CLI` tags from `agyhub_summaries_proto.pb`, restores original titles, removes orphan entries without `.db` files, and moves duplicate `~/.gemini/antigravity-cli/conversations` aside into a backup directory |

### 5. Development & Testing

```bash
go test -v ./...
go build -o antigravity-webui .
```

---

## First-Time Google Sign-In

Start the service (`agy-web fg` or `agy-web bg`) and open the WebUI in your browser (`http://127.0.0.1:3103` locally, or `http://<host-or-tailscale-ip>:3103` remotely). Click **Continue with Google** (or open **Settings → Sign in**).

> **Note:** Google's official `language_server` attempts to open the system browser on the host via `xdg-open` rather than popping a browser tab via JS. On headless Linux machines, our built-in `xdg-open` shim captures the OAuth URL, prints it in the logs (`.runtime/webui.log`), and appends it to `.runtime/oauth-url.txt`.

### Option A: Same-Device / Local Browser (`http://127.0.0.1:3103`)

1. Click **Continue with Google**.
2. Click **Copy sign-in link** below the spinner (or grab the latest URL from `.runtime/oauth-url.txt`).
3. Open the URL in your browser on the same device and complete Google sign-in — Google will redirect to `http://localhost:<ephemeral-port>/...` and finish automatically.

### Option B: Remote / Tailscale / VPS / Headless Server (Recommended for Remote Access)

When accessing the WebUI from another device (e.g., over Tailscale or LAN), the default `loopback` sign-in link redirects back to `localhost:<ephemeral-port>` on the **client** device and will fail to connect to the server. Use Antigravity's built-in **Authorization Code** mode instead:

1. Click **Continue with Google**.
2. Click **`Trouble signing in? Enter authorization code`** below the spinner to switch the login session to authorization-code mode.
3. **After switching**, click **Copy sign-in link** (the link updates automatically; if your browser blocks clipboard access over plain HTTP, copy the latest URL from `.runtime/oauth-url.txt` or `.runtime/webui.log` on the server).
4. Open that URL in any browser and sign in with Google. The callback page will display an **Authorization code**.
5. Paste the code into the **Authorization code** field in the WebUI and click **Submit code**.

*(Fallback if you already finished Google sign-in in default `loopback` mode and landed on a failed `http://localhost:<port>/...` page: copy the full URL from your browser's address bar and run `curl "<full-localhost-callback-url>"` directly in the server's terminal.)*

Credentials are stored natively by Google's `language_server` at `~/.gemini/jetski-standalone-oauth-token`.

---

## Architecture

```text
Browser (Phone / Laptop / LAN)
  │  HTTP / WebSocket (http://<host>:3103)
  ▼
antigravity-webui (Go stdlib reverse proxy)
  ├─ Serves official embedded Antigravity favicon & manifest.webmanifest
  ├─ Replaces placeholder 🎁 favicon tag in HTML SPA routes
  ├─ Proxies UI Sidecar gateways (e.g. Swarm) under same-origin /_sidecar_proxy/<port>/
  ├─ Sets loopback Host / Origin / local CSRF token header
  └─ Passes all JS, CSS, SSE, RPC, and WebSocket streams through unmodified
  │  HTTPS (https://127.0.0.1:<ephemeral-port>)
  ▼
bin/language_server --standalone (Unmodified official Google binary)
  │  gRPC / HTTPS
  ▼
Google Antigravity / CloudCode Backend
```

---

## Notes & Disclaimer

* This project is **not affiliated with or endorsed by Google**.
* It does **not** redistribute any Google binaries (downloaded directly from Google's official servers by the user), does **not** extract or export Google OAuth tokens, and does **not** expose Antigravity as an external model API proxy.
* Intended for **personal, single-user local access only**. Do not expose your instance publicly or share your personal account entitlements with other users.

## Community

* [LINUX DO](https://linux.do)

## License

[MIT](LICENSE)
