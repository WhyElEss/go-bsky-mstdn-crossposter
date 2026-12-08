# go-bsky-mstdn-crossposter

Copies a Bluesky account's posts to Mastodon. Go standard library only, one static binary in a 7 MB container
that runs as a non-root user.

## What is sent

| On Bluesky | On Mastodon |
|---|---|
| Own post | Status; text over the limit is split into a reply chain (paragraphs, then sentences, then words; URLs count as 23 characters and are never cut) |
| Own reply to own post (thread) | Reply to the previous status |
| Reply to someone else | Not sent |
| Own repost of an own post that was sent | Reblog |
| Repost of someone else's post | Not sent |
| Quote of an own post | Reply to its Mastodon copy; if the post is itself a reply in a thread, a link to the Mastodon copy is added |
| Quote of someone else's post | Link to the post on bsky.app; not sent if the author hides posts from logged-out users (`!no-unauthenticated`) |
| Link card | The link is added to the text if it is not there already; a GIF from the app's GIF picker (KLIPY, older Tenor) becomes an image |
| Images (also galleries), video | Attached with their alt text, 4 per status, the rest in following replies; a file over the instance limit is replaced by a link to the post |
| Labels `graphic-media`, `sexual`, `porn`, `nudity` (own or from moderation) | Marked sensitive |
| Language | First post language |
| Reply settings (threadgate) | None → public; any restriction → followers-only (private); replies in a thread are never more public than their parent |
| Mentions | Sent as text without `@` |
| Stop tag (`#nocrosspost` by default) as a tag or plain text, any case | Not sent, nor anything replying to it further down the thread |
| Post deleted on Bluesky | Its Mastodon statuses are deleted (posts up to `DELETE_WINDOW` old) |

Posts older than `POST_TIME_LIMIT` are not sent. Edits made on Bluesky after sending are not copied.

**First start:** with an empty data volume the program only records the current feed and sends nothing.

## Configuration

Environment variables (see `env.example`; `.env` must be mode 600):

| Variable | Default | |
|---|---|---|
| `BSKY_IDENTIFIER` | required | handle or DID |
| `BSKY_APP_PASSWORD` | required | an app password |
| `BSKY_SERVICE` | `https://bsky.social` | where to log in |
| `MASTODON_INSTANCE` | required | e.g. `https://mastodon.social` |
| `MASTODON_TOKEN` | required | scopes `write:statuses write:media` |
| `RUN_INTERVAL` | `5m` | also plain seconds (`300`) |
| `POST_TIME_LIMIT` | `12h` | |
| `CROSS_DELETE` | `true` | |
| `DELETE_WINDOW` | `720h` | |
| `MASTODON_DELETES_PER_CYCLE` | 30 per 30 min ÷ cycles (`5` at `5m`) | Mastodon allows 30 deletes per 30 min; never more than that is sent whatever this is |
| `SKIP_TAGS` | `nocrosspost` | comma-separated |
| `MAX_RETRIES` | `5` | then the post is marked failed |
| `DRY_RUN` | `false` | log `would post …` instead of writing to Mastodon; the state then records fake ids (`dry-status-N`), so delete `state.json` before turning it off |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `HTTP_TIMEOUT` / `MEDIA_TIMEOUT` | `30s` / `5m` | |
| `DATA_DIR` | `/data` | `state.json`, `session.json` (both mode 600), `tmp/` |

## Commands

```
crossposter run          # default: a cycle every RUN_INTERVAL until SIGTERM
crossposter preview -n 30  # what the newest 30 feed items would become; writes nothing
crossposter health       # used by the Docker HEALTHCHECK
crossposter version
```

## Running

```
cp env.example .env && chmod 600 .env   # fill it in
docker compose up -d
docker compose logs -f
```

The image `ghcr.io/whyeless/go-bsky-mstdn-crossposter:<commit>` is built by CI for linux/arm64 and linux/amd64. Set
`CROSSPOSTER_TAG` to a commit, not `latest`. The container runs read-only, without capabilities, as user 65532; only the
`/data` volume is written.

Optional cron jobs on the host (`tools/`): `crossposter-watch.sh` sends an ntfy message when the container is not healthy or
logged errors (`NTFY_URL`, `NTFY_TOPIC`), `crossposter-backup.sh` keeps the last 10 copies of `state.json` in
`~/crossposter-backups`.

## How it works

Each cycle: deleted posts first (a post counts as deleted only when its own PDS answers `RecordNotFound`), then the
newest 100 feed items, oldest first. The state is written atomically after every Mastodon status, so a stop in the
middle of a thread resumes at the next part; each status carries an `Idempotency-Key`, so a retry within an hour
never duplicates. The Bluesky session is stored and refreshed; the app password is used only when the refresh
token no longer works. One failing post never stops the others. See `DESIGN.md`.
