# lunarproxy

One compact daemon that fronts three pluggable backends — **zkAPI** (private
paid inference), **Tor** (system daemon), and **ShadeNet** (local shadenet
proxy) — behind a single **OpenAI-compatible API**. Clients point at one place;
lunarproxy wires and supervises the rest.

Written in Go, standard library only.

## What it does

- **OpenAI-compatible API** (`/v1/chat/completions`, `/v1/models`, streaming
  preserved) that reverse-proxies to the local `zkapi-clientd` daemon.
  Optional Bearer-key auth; JSON 502 when zkapi is down.
- **Transport-agnostic**: the same API serves `tor://`, `shadenet://` and
  direct routing — lunarproxy configures the zkapi profile accordingly.
- **One deposit flow for both networks**: `lunarproxy deposit` wraps each
  backend's own CLI, prints a uniform banner (network, address, minimum
  amount), streams the real output, forwards Ctrl-C (both flows are
  resumable), and never prints tokens.
- **Supervision**: starts/reuses the shadenet proxy and the zkapi daemon,
  restarts crashed children (up to 8×), and shuts everything down on Ctrl-C —
  at any phase (startup included), with a group SIGKILL sweep so no child or
  helper survives. A second Ctrl-C force-quits immediately.

## Install / build

```
cd lunarproxy
go build -o lunarproxy .
```

## Quick start

```
lunarproxy config \
  --transport shadenet \
  --shadenet-addr 127.0.0.1:8118 \
  --shadenet-token @shade-tree-node/.shadenet/proxy-token \
  --shadenet-dir  shade-tree-node/.shadenet \
  --shadenet-bin  shade-tree-node/target/release/shadenet \
  --zkapi-bin     zkapi-clientd/zkapi-clientd \
  --zkapi-config-dir ~/.config/zkapi \
  --api-key my-secret
lunarproxy deposit all     # stake ShadeNet + fund zkAPI (Ctrl-C pauses, resumable)
lunarproxy start           # serves http://127.0.0.1:8790/v1
```

Then any OpenAI client works:

```
curl -s http://127.0.0.1:8790/v1/chat/completions \
  -H 'Authorization: Bearer my-secret' \
  -H 'Content-Type: application/json' \
  -d '{"model":"openai/gpt-oss-20b","messages":[{"role":"user","content":"hi"}]}'
```

## Commands

| Command | Purpose |
| --- | --- |
| `config` | Save settings (flags below). `none` clears most values. |
| `status` | Show redacted config + component reachability. |
| `deposit [zkapi\|shadenet\|all]` | Run the funding/stake flow for the chosen backend, including the zkapi interactive setup when the profile needs it. |
| `start` | Configure + launch the stack and serve the API. Ctrl-C stops all. Runs the zkapi interactive setup itself when needed (TTY) — otherwise points at `deposit zkapi`. |
| `version`, `help` | As expected. |

### Config flags

`--transport tor|shadenet|direct` · `--tor-addr` (default 127.0.0.1:9050) ·
`--shadenet-addr` (default 127.0.0.1:8118) · `--shadenet-token` (`@file` reads
it from a file; `none` clears) · `--shadenet-token-file` · `--shadenet-dir`
(state dir with `config.toml`/`identity.json`; needed for `start` to spawn the
proxy and for `deposit` to `init` a fresh identity) · `--shadenet-bin` ·
`--zkapi-bin` · `--zkapi-config-dir` · `--zkapi-port` (default 8791) ·
`--rewriter-url` / `--rewriter-model` (local rewriter LLM) · `--api-key`
(optional Bearer key for lunarproxy's API; `none` clears) ·
`--testnet-password` (the zkapi sepolia shared testnet password, set once;
`@file` reads it from a file, `none` clears — it is passed to the daemon as
`OA_ZKAPI_TESTNET_PASSWORD`, which overrides everything, so `start` and
`deposit zkapi` never prompt for it) · `--env-file`
(optional `KEY=VALUE` file sourced into child daemons — secrets stay out of
config.json).

Binaries are located by config path first, then `PATH`; there is no automatic
search of the surrounding directories. Install the daemons however you like —
record their locations with `--zkapi-bin` / `--shadenet-bin` (or rely on
PATH). The zkapi profile and shadenet state dirs are likewise whatever you
save with `--zkapi-config-dir` / `--shadenet-dir`; unset `shadenet-dir`
falls back to the shadenet CLI's own default (`~/.config/shadenet`).

Config lives at `~/.config/lunarproxy/config.json` (mode 0600; directory
0700), override with `LUNARPROXY_CONFIG`.

## Deposit flow details

- **zkAPI**: runs `zkapi-clientd --config-dir DIR serve`. When the profile has
  never been set up, the daemon exits asking for `config --setup` —
  lunarproxy then runs that interactive flow itself (password prompts and
  questions are forwarded verbatim; from a non-TTY context it instead points
  you at `lunarproxy deposit zkapi`) and resumes. If `--testnet-password` is
  configured, the daemon receives it via the environment and the setup prompt
  is skipped entirely. While the private balance
  is short it prints lunarproxy's banner with the network (as zkAPI words it,
  e.g. *Ethereum Sepolia (test network)*), the funding address and the
  minimum spending balance. Ctrl-C forwards to the daemon, which preserves
  its recovery records; rerun to resume. When `Ready for inference.`
  appears, the deposit is done.
- **ShadeNet**: with no identity in `--shadenet-dir`, runs `shadenet init`
  (interactive, forwarded verbatim); then `shadenet register-member`, printing
  the stake amount, address and chain label (*Sepolia*, *Ethereum mainnet*,
  *Holesky*). Ctrl-C pauses; rerun resumes. `member is already staked` is a
  clean success.
- Mainnet vs sepolia is always the backend's own wording — lunarproxy never
  guesses the network.

## Privacy notes

- `--transport tor` requires your **system Tor** daemon (lunarproxy does not
  manage it). `--transport shadenet` uses the local shadenet CONNECT proxy;
  if it is not running, lunarproxy spawns it from `--shadenet-dir`.
- lunarproxy only adds an auth hop locally; it never downgrades a transport.
  zkAPI's rule stands: cover traffic and MCP delegation remain Tor-only.
- The shadenet token is stored 0600 and redacted in `status`.

## Backing up credentials and funds

There is no single *file*, but you can converge on a single *directory*.
Secrets live in exactly three places:

1. **lunarproxy's own config** (`~/.config/lunarproxy/config.json`): the
   OpenAI-endpoint API key and the shadenet proxy token (keep it inline,
   not `@file`/`token_file`, or back those files up too).
2. **The zkapi profile** (`--zkapi-config-dir`): everything zkAPI — the
   local signing key, note state, `funding/` deposit/recovery records and
   the per-deployment wallet directories. The daemon itself says it:
   *"The signing key stays in your private zkAPI client config directory;
   back up that directory."*
3. **The shadenet state dir** (`--shadenet-dir`): `identity.json`
   (membership identity), `funding.key` (the wallet key that controls your
   staked bond — lose it and the stake is unrecoverable) and `proxy-token`
   (the CONNECT credential).

Point both backends inside lunarproxy's config dir and one backup covers
everything:

```
lunarproxy config --zkapi-config-dir ~/.config/lunarproxy/zkapi \
                  --shadenet-dir      ~/.config/lunarproxy/shadenet
```

Regenerable and safe to skip: `daemon.lock`, `management-token` (recreated
on serve), and embedded Arti's state/cache (`~/.local/state/shadenet/arti`,
`~/.cache/shadenet/arti` — Tor directory/guard state only, no secrets).

## API surface

- `POST/GET /v1/*` → proxied to zkapi-clientd (OpenAI-compatible; SSE
  streaming preserved via unbuffered flushing).
- `GET /v1/models` → served stale-while-revalidate from a cache warmed at
  startup (the daemon's own list fetch runs through the transport tunnel and
  can take tens of seconds). The last good list is persisted next to the
  config (`models-cache.json`), so even a fresh restart serves it at once
  while the daemon warms up; a stale list is served rather than failing
  during daemon restarts; the cache refreshes in the background every 10
  minutes; a cold miss passes the daemon's own non-200 status and body
  through verbatim.
- `GET /healthz` → `{"lunarproxy":"ok","zkapi":"reachable|down","transport":{...}}`.
- Optional `Authorization: Bearer <api_key>` on `/v1/*` when configured.

## Request stage logging

Every `POST /v1/*` prints its main stages to stdout, even in default
(non-verbose) mode:

```
Request received: "Tell me about dogs .... [184 chars]". Sending to remote model
Still waiting... 30s
Received response: [342 chars]
```

- The preview is the last user message (or a completions `prompt`),
  whitespace-normalized. `[N chars]` appears only when the text is
  truncated; a request that fits is shown in full without a length. A
  tool-continuation request ends with a tool result, so it is shown as
  `[tool result] …` rather than replaying the previous user prompt. Bodies
  over 8 MB are proxied unreported rather than buffered.
- `Received response: [N chars]` is a live counter of response text received
  from the target model — answer content, target reasoning, and tool-call
  names/arguments; on a terminal it updates in place as the response grows
  (redirected output prints the first and final values). The daemon's local
  rewrite prelude is not a response — it arrives before lease acquisition
  and target inference — so it neither starts the counter nor stops
  `Still waiting...`. Each response write is forwarded to the client before
  the counter parses it, so reporting never buffers the stream.
- `Still waiting...` ticks every 30s until the real response starts; for
  streaming requests that is the first answer content, for JSON the
  completed body.
- With a rewriter configured, the daemon's rewrite calls are routed through
  lunarproxy's loopback passthrough (it hands the daemon that address as
  `--rewriter-url`), so the rewrite stage is reported too:
  `Rewrote: "Provide information about dogs ... [214 chars]". Sending to
  remote model`. The first line then reads `... Sending to rewrite`. The
  visible prelude label is `lunarproxy prompt rewrite`.
- Identical rewrite requests are cached in memory (bounded, per lunarproxy
  run). After a daemon restart the daemon re-normalizes earlier user turns to
  rebuild its transcript; the cache replays the exact earlier response, so
  history is not paraphrased differently. Cache hits are logged as
  `Rewrote (cached): …`. A daemon-side transcript cache hit (no rewriter
  HTTP call at all) is reported the same way, so `Sending to rewrite` is
  never followed by silence.
- The passthrough is transparent: it resolves the configured rewriter URL to
  its chat-completions endpoint with exactly the daemon's rules (a URL with
  no path gains `/v1`, a full `/chat/completions` URL is used as-is), calls
  it directly — no environment proxies, no redirects, same timeouts as the
  daemon's own rewriter transport — and forwards the response with framing
  and hop-by-hop headers stripped so nothing is corrupted in transit. The
  `Rewrote:` preview unwraps the rewriter's `{"texts":[…]}` response
  contract. Rewrite-call failures are reported (`Rewrite call failed: …`)
  and the error passed through.
- With no rewriter configured, startup passes `--clear-rewriter` to the
  daemon profile so a stale rewriter address (e.g. a passthrough port from a
  previous run, which is dead) can never linger and break requests.
- Models reads are reported too (`Models request: served from cache (age …)`
  or a cold fetch), so a client retry that turns out to be a model-list
  fetch is visible.

## SSE keep-alive

Clients with body timeouts (undici's `bodyTimeout` and kin) kill a stream
that goes silent while the daemon prepares access or the model thinks — the
access-preparation phase can take minutes with no bytes flowing after the
rewrite notice. So whenever a streaming response goes quiet for 15 seconds,
lunarproxy injects an SSE comment line (`: keep-alive`) — invisible to every
SSE parser — which resets the client's silence timer. Injection never counts
as `Received response` (that starts at the target's first real answer
content), and non-streaming JSON responses are never touched. The watchdog
is stopped and joined from a defer: when a client disconnect makes the
reverse proxy abort the response copy (`http.ErrAbortHandler`), the
keep-alive can never be left writing to a torn-down `ResponseWriter`.

## Process supervision and recovery

lunarproxy treats its children as a supervised tree, not fire-and-forget
processes:

- Each managed child (shadenet, zkapi-clientd) runs in its own process group
  and records an identity-checked pidfile under `~/.config/lunarproxy/run`.
  A second lunarproxy for the same listen address is refused by an instance
  lock, so two supervisors cannot fight over the same children.
- On Linux, children get a parent-death signal, so a lunarproxy panic or
  SIGKILL still takes them down. On the next start, stale pidfiles are
  checked against host, executable and `/proc` start time before a surviving
  child is terminated; an unrelated process is never signaled. Orphans from
  versions that predate pidfiles are also reaped by matching the expected
  executable and full command line (and, for walletd, its `--listen`
  address), so an upgrade cannot be blocked by an old daemon or companion.
- A child exit is detected directly (not by polling a port). Its whole
  process group is swept, so a daemon's orphaned wallet companion cannot
  linger, and the child restarts with capped exponential backoff (1s → 30s).
  The restart budget resets after five healthy minutes.
- The API listener stays up while a child restarts. Requests that arrive
  during that window get lunarproxy's own 502 and an explicit
  `No response: the zkapi daemon is unavailable` line; they are never
  counted as model responses.
- The daemon applies the same parent-death/pidfile discipline to
  `zkapi-walletd`. Its startup funding checks retry transient RPC/companion
  failures with backoff instead of exiting, and an interrupted lease left by
  a killed process is recovered through the companion's journaled
  `/wallet/settle` proof. Recovery never issues a new lease, signs a new
  request, or spends; non-idempotent lease issuance is never blindly
  retried.
- Lease-issuing routes are gated until funding/recovery completes. The
  daemon reports its gate on `/healthz` (`X-ZKAPI-Ready`), and lunarproxy
  waits for it before printing `daemon ready` or starting the public API, so
  client retries cannot race recovery and time out behind it. During the
  gate, direct daemon callers get a fast 503 with `Retry-After`.
