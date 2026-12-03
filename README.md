# airgapbridge (`agb`)

Cross-platform single-binary CLI (`agb`) enabling Frontend developers (**Next.js** and **Vite**) to develop locally and share pre-PR builds with QA against a protected SIT environment (**Microsoft Entra ID / Azure AD SSO** + **VPN-gated Backend APIs**) without copying auth tokens manually.

Built with **pure Go standard library** (zero external dependencies).

---

## How It Works

1. **`agb dev`**:
   - Auto-starts your local dev server (`bun run dev`, `yarn dev`, `pnpm dev`, or `npm run dev`) if not already listening on `localPort`.
   - Starts a local HTTP/HTTPS forward-proxy (`127.0.0.1:8899`) with selective `CONNECT` TLS termination **only** for your SIT domain (`sitUrl`).
   - Launches an isolated Chrome/Edge profile (`--user-data-dir` in OS temp folder) pointing to `sitUrl`.
   - Traffic to `sitUrl` (excluding `bypassPaths`) is routed to `http://127.0.0.1:<localPort>` with HMR WebSocket (`Upgrade`) support; Entra ID (`login.microsoftonline.com`), `bypassPaths`, and VPN-gated backend APIs pass through untouched.
2. **`agb qa`**:
   - Builds your production bundle (`buildCommand`, e.g. `pnpm build` / `npm run build`), serves the build output (`qaCommand`, e.g. `pnpm start` on port `3000` for Next.js SSR or built-in Go static server for SPAs), opens a `cloudflared` tunnel (`https://*.trycloudflare.com`), copies the tunnel URL to your clipboard, and generates `airgapbridge-qa-rules.json` so QA can test your production build on `sitUrl` with real SSO.
   - **Static SPAs (Vite / CRACO / CRA / Vue / Next.js `output: 'export'`):** serves `dist/`, `build/`, or `out/` directly from Go with SPA `index.html` fallback (**0 Node.js server processes** during QA).
   - **Next.js SSR:** automatically runs a lightweight built-in static asset offload proxy in front of `qaPort` that serves `.next/static/*` (immutable) and `public/*` directly from Go while forwarding SSR, NextAuth, `/api/*`, and `/_next/image` to your Next.js server (reducing Node.js CPU/RAM load when sharing with multiple QA engineers).
3. **`agb qa-dev`**:
   - Ensures your local dev server (`devCommand` on `localPort`) is running, opens a `cloudflared` tunnel, copies the tunnel URL to your clipboard, and generates `airgapbridge-qa-rules.json` when you want QA to test directly against your live dev server.

---

## Installation

### Option 1: Quick Install via `curl` (Recommended — No Go Required)
*(Uses `releases/latest/download` — or replace with `releases/download/v1.4.1` to pin a specific version.)*

#### macOS (Apple Silicon & Intel) — Raw Binary
```bash
case "$(uname -m)" in arm64|aarch64) ARCH=arm64;; *) ARCH=amd64;; esac
curl -fsSL -o agb \
  "https://github.com/ertroz/airgapbridge/releases/latest/download/agb-darwin-${ARCH}"
chmod +x agb
sudo mv agb /usr/local/bin/agb
agb --version
```

#### macOS — From `.zip`
```bash
case "$(uname -m)" in arm64|aarch64) ARCH=arm64;; *) ARCH=amd64;; esac
curl -fsSL -o agb.zip \
  "https://github.com/ertroz/airgapbridge/releases/latest/download/agb-darwin-${ARCH}.zip"
unzip -o agb.zip
chmod +x agb
sudo mv agb /usr/local/bin/agb
rm agb.zip
agb --version
```

#### Linux (amd64)
```bash
curl -fsSL -o agb.zip \
  "https://github.com/ertroz/airgapbridge/releases/latest/download/agb-linux-amd64.zip"
unzip -o agb.zip
chmod +x agb
sudo mv agb /usr/local/bin/agb
rm agb.zip
agb --version
```

#### Windows (PowerShell)
```powershell
Invoke-WebRequest -Uri "https://github.com/ertroz/airgapbridge/releases/latest/download/agb-windows-amd64.zip" -OutFile "agb.zip"
Expand-Archive -Path "agb.zip" -DestinationPath "$env:USERPROFILE\bin" -Force
Remove-Item "agb.zip"
```

### Option 2: Build or Install from Source (Requires Go 1.24+)

```bash
# Run tests
go test -v ./...

# Build for current OS
go build -o ./bin/agb ./cmd/agb

# Or install directly into $GOPATH/bin
go install ./cmd/agb

# Cross-compile all release binaries
GOOS=linux   GOARCH=amd64 go build -o ./bin/agb ./cmd/agb
GOOS=darwin  GOARCH=arm64 go build -o ./bin/agb-darwin-arm64 ./cmd/agb
GOOS=darwin  GOARCH=amd64 go build -o ./bin/agb-darwin-amd64 ./cmd/agb
GOOS=windows GOARCH=amd64 go build -o ./bin/agb-windows-amd64.exe ./cmd/agb
```

*(Note: `./cmd/airgapbridge` is still kept as a backward-compatible entrypoint wrapper if any local build script references it.)*

---

## Updating

### Option 1: Built-in Self-Update (`agb update`, available in `v1.4.1+` — Recommended)

```bash
# Check if a newer release is available without installing
agb update --check

# Update to the latest GitHub Release
agb update

# On macOS/Linux, if /usr/local/bin requires elevated permissions:
sudo agb update

# Install or roll back to a specific version
agb update --version v1.4.1
```

*(Tip: if you hit GitHub API rate limits on a corporate VPN, export `GITHUB_TOKEN=<your-token>` before running `agb update`.)*

### Option 2: Manual Update from GitHub Releases (required if currently on `< v1.4.1`)

#### macOS (Apple Silicon & Intel)
```bash
case "$(uname -m)" in arm64|aarch64) ARCH=arm64;; *) ARCH=amd64;; esac
curl -fsSL -o agb \
  "https://github.com/ertroz/airgapbridge/releases/latest/download/agb-darwin-${ARCH}"
chmod +x agb && sudo mv agb /usr/local/bin/agb
agb --version
```

#### Linux (amd64)
```bash
curl -fsSL -o agb \
  "https://github.com/ertroz/airgapbridge/releases/latest/download/agb-linux-amd64"
chmod +x agb && sudo mv agb /usr/local/bin/agb
agb --version
```

#### Windows (PowerShell)
```powershell
Invoke-WebRequest -Uri "https://github.com/ertroz/airgapbridge/releases/latest/download/agb-windows-amd64.exe" -OutFile "$env:USERPROFILE\bin\agb.exe"
agb --version
```

*(If upgrading from `airgapbridge` <= `v1.2.0`, you can optionally keep a compatibility symlink: `sudo ln -sf /usr/local/bin/agb /usr/local/bin/airgapbridge`.)*

### Option 3: Update from Local Source

#### With local Go 1.24+
```bash
git pull origin main
go build -ldflags="-s -w" -o agb ./cmd/agb
sudo mv agb /usr/local/bin/agb
agb --version
```

#### Without local Go (using Docker on macOS)
```bash
git pull origin main
ARCH=$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')
docker run --rm -v "$PWD:/app" -w /app -e GOOS=darwin -e GOARCH="$ARCH" golang:1.24 \
  go build -ldflags="-s -w" -o agb ./cmd/agb
sudo mv agb /usr/local/bin/agb
agb --version
```

---

## Usage Workflow

### 1. Initialize Project (`agb init`)
Run inside your Next.js or Vite project root. This creates `airgapbridge.config.json` without modifying your app's business logic.

```bash
# Interactive setup
agb init

# Non-interactive setup
agb init \
  --sit-url https://sit-app.company.com \
  --port 3000 \
  --bypass "^/api/auth/.*,^/login/callback.*" \
  --yes
```

Generated `airgapbridge.config.json` (Next.js example):
```json
{
  "sitUrl": "https://sit-app.company.com",
  "localPort": 3000,
  "devCommand": "pnpm dev",
  "qaPort": 3000,
  "buildCommand": "pnpm build",
  "qaCommand": "pnpm start",
  "bypassPaths": [
    "^/api/auth/.*",
    "^/login/callback.*"
  ],
  "tunnelProvider": "cloudflared"
}
```

Package manager auto-detection priority:
1. `bun.lock` / `bun.lockb` → `bun run dev` / `bun run build` / `bun run start` (Next.js) or `bun run preview` (Vite)
2. `yarn.lock` → `yarn dev` / `yarn build` / `yarn start` or `yarn preview`
3. `pnpm-lock.yaml` → `pnpm dev` / `pnpm build` / `pnpm start` or `pnpm preview`
4. `package-lock.json` (or fallback) → `npm run dev` / `npm run build` / `npm run start` or `npm run preview`

### 2. Local SSO Development (`agb dev`)
```bash
agb dev
```
- Signs in via real Entra ID SSO on `sitUrl` inside the isolated browser window.
- Edits to your Next.js / Vite code hot-reload (HMR) immediately via WebSocket upgrade.
- Press `Ctrl+C` (or close the browser window) to stop all spawned processes and delete the temporary browser profile.

### 3. Share Pre-PR Build with QA (`agb qa` & `agb qa-dev`)
Requires [`cloudflared`](https://developers.cloudflare.com/cloudflare-one/connections/connect-networks/downloads/) installed in your `PATH`:
- **macOS:** `brew install cloudflared`
- **Windows:** `winget install --id Cloudflare.cloudflared`
- **Linux:** Install via package manager or Cloudflare binary release

> **No Cloudflare Account or Dashboard Config Required:**
> `agb qa` and `agb qa-dev` use **Cloudflare Quick Tunnels** (`cloudflared tunnel --url http://localhost:<port>`). You do **not** need `cloudflared tunnel login`, a Cloudflare account, API tokens, or DNS setup—a temporary `https://*.trycloudflare.com` URL is generated automatically per session and torn down on `Ctrl+C`.

```bash
# Recommended: build production bundle, serve it, and open QA tunnel
agb qa

# Or skip rebuild if you already built manually
agb qa --skip-build

# Or expose the live dev server directly
agb qa-dev
```
1. Send the generated `airgapbridge-qa-rules.json` file to your QA engineer.
2. QA imports it into **Header Editor** (default) or **Requestly** (`--format requestly`).
3. QA opens `sitUrl`, logs in via Entra ID SSO, and tests your build seamlessly.

---

## CLI Reference

### Global Commands
| Command | Description |
| :--- | :--- |
| `agb init [flags]` | Generate `airgapbridge.config.json` in the current working directory |
| `agb dev [flags]` | Start local dev server, selective TLS proxy, and isolated browser |
| `agb qa [flags]` | Build production bundle, serve build output, start `cloudflared` tunnel, and generate QA rules |
| `agb qa-dev [flags]` | Start local dev server, `cloudflared` tunnel, and generate QA rules |
| `agb update [flags]` | Update `agb` to the latest (or pinned) GitHub Release |
| `agb version` | Print CLI version (`-v`, `--version`) |
| `agb help` | Show help (`-h`, `--help`) |

### `agb init` Flags
| Flag | Default | Description |
| :--- | :--- | :--- |
| `--sit-url <url>` | *(required)* | Target SIT frontend URL (e.g. `https://sit-app.company.com`) |
| `--port <port>` | `3000` (Next.js) / `5173` (Vite) | Local dev server port |
| `--qa-port <port>` | `3000` (Next.js) / `4173` (Vite) | QA build server port |
| `--pm <pm>` | Auto-detected from lockfile | Package manager override: `bun`, `npm`, `yarn`, `pnpm` |
| `--dev-command <cmd>` | Auto-detected from `--pm` | Custom local dev command |
| `--build-command <cmd>` | Auto-detected from `--pm` | Custom QA build command |
| `--qa-command <cmd>` | Auto-detected from `--pm` & framework | Custom QA serve/preview command |
| `--bypass <patterns>` | `^/api/auth/.*,^/login/callback.*` | Comma-separated regex patterns routed to real SIT |
| `-y, --yes` | `false` | Skip interactive prompts and use flags/defaults |

### `agb dev` Flags
| Flag | Default | Description |
| :--- | :--- | :--- |
| `--pm <pm>` | From config / lockfile | Package manager override: `bun`, `npm`, `yarn`, `pnpm` |
| `--port <port>` | From `airgapbridge.config.json` | Override local dev server port |
| `--proxy-port <port>` | `8899` | Override local HTTP/HTTPS proxy listen port |
| `--browser <path>` | Auto-detected Chrome/Edge | Explicit path to Chrome or Edge executable (or `AIRGAPBRIDGE_BROWSER` env) |
| `--no-browser` | `false` | Run proxy + dev server without launching a browser |
| `-i, --interactive` | `false` | Attach terminal stdin/stdout to dev server |

### `agb qa` Flags
| Flag | Default | Description |
| :--- | :--- | :--- |
| `--pm <pm>` | From config / lockfile | Package manager override: `bun`, `npm`, `yarn`, `pnpm` |
| `--port <port>` | `qaPort` (`3000` Next.js / `4173` Vite) | Override QA build server port |
| `--build-command <cmd>` | From `airgapbridge.config.json` | Override QA build command |
| `--qa-command <cmd>` | From `airgapbridge.config.json` | Override QA serve/preview command |
| `--skip-build` | `false` | Skip running the build command and serve existing build output |
| `--no-static-offload` | `false` | Disable built-in Go static server (SPA) and Next.js static offload proxy |
| `-o, --output <file>` | `airgapbridge-qa-rules.json` | Output filename for generated QA rules |
| `--format <fmt>` | `header-editor` | QA rules output format: `header-editor` or `requestly` |
| `--protocol <proto>` | `http2` | Cloudflared transport protocol: `http2`, `quic`, `auto` |
| `-i, --interactive` | `false` | Attach terminal stdin/stdout to build & QA server |

### `agb qa-dev` Flags
| Flag | Default | Description |
| :--- | :--- | :--- |
| `--pm <pm>` | From config / lockfile | Package manager override: `bun`, `npm`, `yarn`, `pnpm` |
| `--port <port>` | `localPort` in `airgapbridge.config.json` | Override local dev server port |
| `-o, --output <file>` | `airgapbridge-qa-rules.json` | Output filename for generated QA rules |
| `--format <fmt>` | `header-editor` | QA rules output format: `header-editor` or `requestly` |
| `--protocol <proto>` | `http2` | Cloudflared transport protocol: `http2`, `quic`, `auto` |
| `-i, --interactive` | `false` | Attach terminal stdin/stdout to dev server |

### `agb update` Flags
| Flag | Default | Description |
| :--- | :--- | :--- |
| `--check` | `false` | Check if a newer release is available without downloading or installing |
| `--version <ver>` | *(latest)* | Install a specific release tag (e.g. `v1.4.1` or `1.4.1`) |
| `--force` | `false` | Re-download and replace even if already on the target version |

---

## Framework Compatibility Notes

If your framework blocks requests from the SIT hostname or `*.trycloudflare.com`, `agb` prints a startup warning with the snippet to add:

- **Next.js (`next.config.ts` / `next.config.mjs`) — for `dev` / `qa-dev`:**
  ```ts
  allowedDevOrigins: ['sit-app.company.com', '*.trycloudflare.com'],
  ```
- **Vite (`vite.config.ts`) — for `dev` / `qa-dev` (`server`) and `qa` (`preview` when `--no-static-offload` or custom `--qa-command` is used):**
  ```ts
  server: {
    cors: true,
    allowedHosts: true,
  },
  preview: {
    cors: true,
    allowedHosts: true,
  },
  ```
