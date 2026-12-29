# DevOpsWatchtower

Self-hosted monitoring in two static Go binaries, with a built-in dashboard:

- **`watchtower`**, the collector: takes pushes, stores them in an embedded Prometheus TSDB (1 s samples for
  3 days, 1 minute rollups for 90 days, 1 hour for 2 years), runs alarm rules and uptime checks, mails
  alarms, and serves the dashboard and its API over HTTPS with its own Let's Encrypt certificate.
- **`watchtower-agent`**, on each Linux host: reads CPU, memory, disks, network and containers from `/proc`,
  `/sys` and Docker every second, keeps them on disk until the collector acks them, and pushes. It never
  listens on a port. In an ECS task it watches the task instead. On a Mac it reads the same numbers from
  macOS every 10 seconds, runs as a launchd service, and says goodbye before the Mac sleeps.

What else it does:

- **Sign-in with passkeys or emailed links**, no passwords. Admins and viewers. Optionally, people link
  their account to an OpenID Connect provider and are then signed in by it (see "Sign-in through a provider").
- **A dashboard**: the fleet, each host's history from a minute to 2 years with zoom and compare, a live
  1-second view, alarms with silences, deployments, settings. Sections fold, and long lists come in pages. Cmd/Ctrl+K searches; `?` lists shortcuts.
- **Alarm rules and checks** in YAML: thresholds, increases, absence, age, HTTP and Postgres checks.
- **Deployment windows**: deploy tools open one, alarm email for its scope waits until it ends, and DevOpsWatchtower
  says when the target has settled back to its usual behaviour.
- **Apps and ECS services** without an agent: apps push JSON; ECS services are read from AWS.
- **Organizations**: one collector can serve many groups, each seeing only its own (`--orgs`).
- **Public status pages** with incidents, planned maintenance and email subscriptions.
- **Your own name and logo** from a directory, no rebuild (`--brand`).
- **Agent updates from the dashboard**: the collector offers its agents its own release.
- **Enroll my Mac**: one command, made on the dashboard, installs and enrolls the agent on a Mac.

## Run your own

See **[docs/self-hosting.md](docs/self-hosting.md)**: a collector on one small Linux machine with a public
name, the first admin, hosts, upgrades, branding and organizations. In short, on the collector's host:

```sh
curl -fsSLO https://github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/releases/download/v0.14.0/watchtower_v0.14.0_linux_arm64.tar.gz
tar xzf watchtower_v0.14.0_linux_arm64.tar.gz && cd watchtower_v0.14.0_linux_arm64
sudo WATCHTOWER_FLAGS="--origin https://watch.example.com --acme-domain watch.example.com" \
  WATCHTOWER_COLLECTOR=https://watch.example.com ./install.sh collector
sudo -u watchtower /usr/local/bin/watchtower admin --data /var/lib/watchtower/collector --origin https://watch.example.com invite you@example.com
```

Check each tarball against the release's `SHA256SUMS` before you unpack it. On AWS, the
[DevOpsFoundry](https://github.com/Intrepid-Rhino-Labs/terraform-aws-devopsfoundry) `watchtower` Terraform module does
all of this, with mail through SES and a data volume that outlives the instance.

## Using it

The command line, for reference:

```sh
watchtower --listen 127.0.0.1:7700 --data /var/lib/watchtower/data --origin https://watchtower.example.com \
  --smtp email-smtp.us-east-1.amazonaws.com:587 --smtp-from alarms@example.com --smtp-user SMTP_USERNAME
watchtower admin --data /var/lib/watchtower/data --origin https://watchtower.example.com invite you@example.com
watchtower admin --data /var/lib/watchtower/data enrollment-code servers
watchtower-agent enroll --collector https://watchtower.example.com --code ABCDE-FGHJK-LMNPQ-RSTUV --source web-1
watchtower-agent --collector https://watchtower.example.com --source web-1
watchtower-agent --print
```

The SMTP password comes from `WATCHTOWER_SMTP_PASSWORD`, never a flag. `admin invite` prints a one-time link
that creates the person on first use; after that, people sign in with a passkey or an emailed link. A host
trades an enrollment code (single use, 10 minutes) or a group key (reusable, from `WATCHTOWER_GROUP_KEY`) for
a push token that pushes for its own source only. Every request checks the token, so a revoked token is
refused from its next push. A source keeps its group: a code, key, minter or app token for a source that
holds a live token in another group is refused (409) until an admin revokes that token. Enrolling a source
again in its own group, as a rebuilt host does, revokes its old token.

### Sign-in through a provider

DevOpsWatchtower keeps its own accounts. A collector can also offer sign-in through one OpenID Connect provider,
named by its issuer URL (your own app, Google, Okta and so on). It is off unless `--oidc-issuer` is set:

```sh
WATCHTOWER_OIDC_CLIENT_SECRET=... watchtower --origin https://watchtower.example.com \
  --oidc-issuer https://id.example.com --oidc-client-id watchtower --oidc-name "Example ID"
```

- Register the collector with the provider as a confidential client with the redirect URI
  `<origin>/auth/sso/callback`, the `openid` and `email` scopes, and `client_secret_basic`. The secret comes
  from `WATCHTOWER_OIDC_CLIENT_SECRET`, never a flag. The collector reads the provider's discovery document
  at `<issuer>/.well-known/openid-configuration` when first needed, not at start.
- **Linking, not replacement.** A signed-in person links their account in Settings > Profile ("Link your
  account"); the collector keeps the provider's issuer and subject for them. Only a linked account can sign
  in through the provider, and nobody is created by it: invite people as before. Each person links once.
- **Passkeys and emailed links keep working**, and they are the way in when the provider is down.
- **Second factor.** By default (`--oidc-require-mfa`, on) a sign-in is refused unless the ID token shows a
  second factor: an `amr` that holds `mfa`, or, when `--oidc-mfa-acr 2fa,...` is set, an `acr` among those
  values. `--oidc-require-mfa=false` turns this off, for a provider that says nothing of how people signed in.
- **Silent sign-in.** With `--oidc-silent linked` (the default), a browser that linked or signed in with the
  provider before, opening a dashboard page without a session, goes to the provider with `prompt=none`
  first. Someone signed in there comes straight back signed in, with nothing to press; anyone else
  (`login_required`, any error, or the provider down) lands on the normal sign-in page, and that browser does
  not try again until the browser is restarted. Signing out stops it the same way. `always` tries in every
  browser; `off` never does, leaving the "Sign in with ..." button on the sign-in page.
- Each sign-in uses the authorization code flow with PKCE (S256), a state bound to the browser by a cookie
  and a nonce; the ID token's signature is checked against the provider's JWKS, with its issuer, audience
  and expiry. No refresh tokens are kept: the collector's own session (30 days, sliding) is what a sign-in
  gives.
- With `--org-domain`, only the collector's own address offers it, for people in the home organization.

Alarm rules and probes live in a YAML file passed with `--rules` (kinds `threshold`, `increase`, `absence`,
`age` and `probe`; HTTP and Postgres probes, the Postgres connection string read from the environment
variable the probe names). Apps that do not run the agent push JSON with an app push token from Settings:

```sh
curl -H "Authorization: Bearer $TOKEN" -d '{"source": "agents-api", "samples": [{"metric": "agents.queue.depth", "labels": {"queue": "runner"}, "type": "gauge", "value": 3}]}' https://watchtower.example.com/api/v1/push
curl -H "Authorization: Bearer $TOKEN" -d '{"source": "agents-api", "title": "deploy 1.4.2"}' https://watchtower.example.com/api/v1/events
```

The rules file's `notify` list says who gets email. A plain address gets alarms only; an entry
`{email: ..., alarms: true, deploy_start: true, deploy_end: true}` gets the kinds it names. People with an
account choose the same three kinds in Settings, and their choice wins over the list. The Alarms page shows
who gets each kind and why.

A host that stops on purpose says goodbye: the agent sends one after its last push on SIGTERM, and on EC2
when a spot interruption notice appears (it polls instance metadata every 5 seconds; `--imds ""` turns that
off). The collector retires the source, so its absence alarm does not fire, and its next push brings it
back.

A goodbye is one try as the machine goes down, so it can be missed. With `imports: {ec2: {}}` in the rules
file (`region` and `every`, default 1m, are optional), the collector also asks EC2 about each silent host
that reported an EC2 instance id, with its own AWS credentials (`ec2:DescribeInstances`), and retires those
whose instance is terminated or shutting down. An instance EC2 no longer knows counts as terminated only if
EC2 showed it to this collector while it ran, so a host in another account or region is never retired this
way. An admin can also take a host that is down off the fleet from its page (Remove from fleet).

A release that replaces a host can retire the old one itself, with the deploy token it already holds, so
nothing waits on a goodbye that may not arrive:

```sh
curl -X POST -H "Authorization: Bearer $DEPLOY_TOKEN" -d '{"reason": "replaced", "force": true}' https://watchtower.example.com/api/v1/sources/old-host/retire
```

`reason` is `replaced` (the default) or `removed`, and the body may be left out. A source that never
pushed is refused (404), and so is one that reported in the last 5 minutes (409) unless `force` is true,
which is for a host the release stopped a moment ago. Retiring a source that is already retired succeeds
and changes nothing (`"already": true`). A signed-in admin may make the same call. On the collector's own
host, `watchtower admin --data DIR --origin URL retire <source> [--reason replaced|removed] [--force]` does
it with no token to hand: it asks the running collector at `--origin`, with a deploy token it makes and
revokes. A retired source's absence alarm ends with no email, and its next push brings it back.

A host that should never stop is marked **Must stay up** on its page (an admin's choice, per host). It is
never retired: its goodbye, or EC2 saying its instance is terminated, fires the collector's own alarm
`must-stay-missing` at once, and so does 2 minutes of silence. The rules file's absence rules leave such a
host to that alarm, which emails like any other, can be silenced, and resolves when the host reports again.

Deploy tools open a deployment window, during which alarm email for its scope is held and sent together
when the window ends. Make a deploy token with `watchtower admin deploy-token <name>` or in Settings:

```sh
curl -H "Authorization: Bearer $WTD" -d '{"target": "agents-api", "scope": {"sources": ["web-1"], "probes": ["api"]}, "estimate_seconds": 600, "version": "v1.4.2"}' https://watchtower.example.com/api/v1/deployments
curl -H "Authorization: Bearer $WTD" -d '{"seconds": 300, "reason": "slow roll"}' https://watchtower.example.com/api/v1/deployments/$ID/extend
curl -H "Authorization: Bearer $WTD" -d '{"note": "health 200"}' https://watchtower.example.com/api/v1/deployments/$ID/live
curl -H "Authorization: Bearer $WTD" https://watchtower.example.com/api/v1/deployments/$ID/settled
curl -H "Authorization: Bearer $WTD" -d '{"outcome": "succeeded"}' https://watchtower.example.com/api/v1/deployments/$ID/done
```

A window not extended or finished by its deadline expires, and everyone who gets alarms is told. `settled`
compares the scope's series with how they behaved in the hour before the start. The estimate and the settle
window are learned per target once 5 deployments have finished. `live` says the new version is up and passed
the tool's checks; the window stays open until `done`, but clients waiting until live carry on at once
instead of waiting out the settle.

Machines that should hold off while a deploy runs, such as an app's clients, read the windows with a read
token instead of a deploy token, which they could use to open and close windows. Make one kept to the
deployments of one target, with `watchtower admin read-token computers --scopes deployments --targets
agents-api` or in Settings. It sees each window's `id`, `target`, `state`, `started_ms`, `estimate_seconds`,
`deadline_ms`, `live_ms`, `ended_ms`, `outcome` and `version`, not its notes or who opened it, and can change nothing:

```sh
curl -H "Authorization: Bearer $WTR" 'https://watchtower.example.com/api/v1/deployments?target=agents-api&state=running'
curl -H "Authorization: Bearer $WTR" "https://watchtower.example.com/api/v1/deployments/$ID/wait?until=live&timeout=60s"
curl -H "Authorization: Bearer $WTR" https://watchtower.example.com/api/v1/deployments/$ID/settled
```

`wait` answers as soon as the window is no longer running, or after the timeout (1 to 120 seconds, 60 by
default) with it still running; ask again then. With `until=live` it also answers as soon as the deploy tool
says the new version is live (`live_ms` set, `state` still `running`): carry on when `live_ms` is set or
`state` is not `running`. A deploy that fails before going live releases it by ending. An extended window moves its `deadline_ms`.

A service that should hear before its target is deployed, to warn the people using it, registers a deploy
hook, in Settings > Deploy hooks or with `watchtower admin deploy-hook agents-api --url
https://app.example.com/hooks/watchtower --timeout 30s` (`--on-timeout hold`, `deploy-hooks` lists them,
`deploy-hook-delete <id>` removes one). Each window for the target posts `deployment.starting` to it, signed
with the hook's secret (shown once), and is `ready` once every hook has answered 2xx or timed out. The deploy
tool waits for that before it restarts anything:

```sh
curl -H "Authorization: Bearer $WTD" "https://watchtower.example.com/api/v1/deployments/$ID/wait?until=ready&timeout=60s"
```

Carry on when `ready_ms` is set or `state` is not `running`; a window for a target without hooks is ready
when it opens. `hooks_failed` names the hooks set to `hold` that did not answer, for the tool to decide on.
Hooks also hear `deployment.live` and `deployment.ended`, without being waited on. Hooks are called only over
HTTPS at public addresses, unless the collector runs with `--deploy-hooks-private`. `docs/deploy-hooks.md`
has the calls and how a service checks them, and `AGENTS.md` what a service and its front end do with them.

The agent keeps every batch on disk, compressed, until the collector acks it, and drops the oldest past
64 MB or 24 hours. Queries, for a signed-in person: `GET /api/v1/query?metric=host.load.1&source=web-1&start=15m`
and `GET /api/v1/sources`.

Agents and scripts that study load and usage over time read history with a read token holding `history`:
`watchtower admin read-token capacity --scopes sources,history`, or Settings > Tokens > Read. It reads each
host's charts (CPU, load, memory, swap, network, disk IO and disk space, as percentages and rates) over any
window up to two years, the series of any metric, and a source's metric names and containers:

```sh
curl -H "Authorization: Bearer $WTR" 'https://watchtower.example.com/api/v1/hosts/web-1?range=30d'
curl -H "Authorization: Bearer $WTR" 'https://watchtower.example.com/api/v1/hosts/web-1?start=2026-10-01T00:00:00Z&end=2026-10-08T00:00:00Z'
curl -H "Authorization: Bearer $WTR" 'https://watchtower.example.com/api/v1/query?metric=host.load.1&source=web-1&start=720h&agg=max'
curl -H "Authorization: Bearer $WTR" 'https://watchtower.example.com/api/v1/hosts/web-1/metrics'
```

Raw samples are kept for the collector's `--retention` (72 hours by default), minute rollups for 90 days and
hour rollups for two years. A host's charts pick the tier by window (`tier` and `step_ms` in the answer say
which). So does `query`, by how far back `start` is, or by `tier=raw|minute|hour`; a rollup's series each
carry an `agg` label, one of `min`, `max`, `sum`, `count`, `last` and, for counters, `increase`, and `agg=`
keeps one (and on its own reads a rollup, however recent `start` is). Add `sources` to the token to list the hosts first with `GET /api/v1/fleet`.

A read token holding `alarms` reads `GET /api/v1/alarms`: the alarms now, their recent history, the rules
and the silences, never who gets the email or who made a silence. `--groups hosts,web` (or Source groups in
Settings > Tokens, or `"groups"` in `POST /api/v1/admin/read-tokens`) keeps a token to those groups' sources: the fleet and source lists hold only
them, and never an ECS task, cluster or service; another group's host, containers or metrics answer 404;
`query` must name one of its sources with `source=`; `ecs/tasks` is refused; and alarms, history and
silences are only its sources', with no rules, since a rule may name other groups. It may not name the
`computers` group, which holds ECS task agents. Deployments are not kept to groups; `--targets` does that.

## Build and check

Go 1.27.4 or newer, and Node for the dashboard.

```sh
make check        # go vet and staticcheck (for the host OS and for linux), then go test ./...
make build        # static binaries in bin/
make web          # the dashboard, into web/dist, which the collector embeds
make e2e          # the dashboard's browser tests
make linux-test   # the tests inside a golang container, which runs the linux-only collectors
deploy/release.sh v1.2.3   # release tarballs and SHA256SUMS in dist/
go run ./internal/devserver   # the dashboard on http://localhost:7799 with made-up hosts
```

Collection runs on Linux and macOS. The macOS collector needs cgo (Xcode's command line tools); a build
without cgo collects nothing. On a Mac, `WATCHTOWER_COMPARE=1 go test -run TestCompareWithMacTools
./internal/collect` checks its readings against iostat, vm_stat, sysctl, netstat and df.

On a Mac the agent says goodbye for `sleep` before the Mac sleeps, so the fleet shows it asleep and raises
no alarm; its first push after waking brings it back. A collector older than v0.24.0 refuses that
reason, and the agent then says `shutdown` instead. It collects every 10 s, every 20 s on battery, and
sends `host.battery.percent`, `host.battery.charging` and `host.battery.on_battery`.

## Limits

- An acked push survives the collector being killed, but not a kernel crash or power loss of its host. The
  embedded TSDB fsyncs its write-ahead log only when a segment closes, so such a crash can lose recently
  acked samples. Accepted for v1.
- On a host collecting every second, the 64 MB buffer cap holds roughly 15 hours of outage, not 24.

## Memory and resources

- The collector sets Go's soft memory limit to 90% of its service's `MemoryHigh` (the unit sets 80% of the
  machine), or to `GOMEMLIMIT` when that is set. Past `MemoryMax` (90%) systemd restarts it alone.
- It logs `msg=memory` every 5 minutes (`--memory-log`): heap, the largest heap since the last line and
  when, goroutines, series in memory in each tier (raw, minute, hour), sources in the live view, pushes in
  progress and turned away. Profiles are served on `127.0.0.1:6060/debug/pprof/`
  (`--debug-listen`, loopback only): `go tool pprof http://127.0.0.1:6060/debug/pprof/heap` on the machine.
- At most `--ingest-slots` pushes (two per CPU, at least 4) are read at once; the rest wait up to 2 seconds,
  then get 503 and the agent retries after its backoff.
- The agent's unit keeps it below the host's own work: a fifth of the default CPU and disk weight, at most
  half a CPU, restarted past 256 MB, and first for the OOM killer. A collector that is down or slow costs a
  host only the agent's bounded retries and its 64 MB on-disk buffer.

## Security

Report a vulnerability privately: see [SECURITY.md](SECURITY.md).

## Licence

Apache-2.0, in `LICENSE`; `NOTICE` names the software it builds on, and each release tarball carries their
licences in `third_party/`. The default art is the DevOpsWatchtower by IntrepidRhino identity (`web/public`); a self-hosted collector
may replace it with its own (`--brand`).
