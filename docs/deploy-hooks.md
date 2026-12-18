# Deploy hooks

A service asks to be told before its target is deployed, so it can tell its front ends and get ready, and
the deploy waits until it has answered. `AGENTS.md` says what a service and its front end do with it.

## Why

Without a hook, a service learns of a deploy by reading the deployment windows on a timer, and the deploy
tool cannot know whether it has read the window before it restarts it, so it waits a guessed interval. A
hook turns that into an answer: the service says it is ready, or its timeout passes.

## Registering a hook

An admin registers a hook for a target, in Settings > Deploy hooks or with

```sh
watchtower admin deploy-hook agents-api --url https://app.example.com/hooks/watchtower --timeout 30s --on-timeout proceed
watchtower admin deploy-hooks [target]       # list them
watchtower admin deploy-hook-delete <id>     # remove one
```

- `target`: the deployment target it is for. A target may have up to 10 hooks, one per service that cares.
- `url`: HTTPS. Plain HTTP is taken only by a collector run with `--deploy-hooks-private` (the admin command
  takes it with `--allow-http`, and the collector still calls it only with that flag).
- `timeout_seconds`: how long a window waits for an answer, 1 to 300, 30 by default.
- `on_timeout`: `proceed` (the default) or `hold`. `proceed` lets the window be ready without it; `hold`
  names it in the window's `hooks_failed` for the deploy tool to decide on.
- A signing secret (`whs_...`), made by DevOpsWatchtower and shown once. The collector keeps it, since it signs
  with it; it is never sent in an answer again.

Only admins register hooks, so the URL the collector calls is chosen by someone trusted, not by whoever
holds a deploy token. Adding and deleting a hook go in the audit log. Settings' Test button sends the hook
`deployment.test` and shows how it answered.

### Where the collector calls

By default a hook is called only over HTTPS at a public address. The address is checked when the collector
connects, after DNS, so a name cannot lead it elsewhere. Link-local addresses (cloud instance metadata among
them), multicast and unspecified addresses are never called. Loopback, private (10/8, 172.16/12,
192.168/16, fc00::/7) and carrier-grade NAT (100.64/10) addresses are called only with
`--deploy-hooks-private`, for a collector beside the services it deploys. That flag cannot be used with
`--signup`, as any organization's admin could then reach the collector's network. No proxy is used and no
redirect is followed.

## What DevOpsWatchtower sends

On `POST /api/v1/deployments` for a target with hooks, DevOpsWatchtower answers at once, with `ready_ms: null` and
`hooks` the number of hooks called, and calls every hook for the target at the same time:

```http
POST /hooks/watchtower
Content-Type: application/json
User-Agent: Watchtower-Hooks
Watchtower-Event: deployment.starting
Watchtower-Delivery: dlv_9f2c...      (the same on each retry of one call, for deduplication)
Watchtower-Signature: t=1764770000,v1=<hex HMAC-SHA256 of "<t>.<body>" with the hook's secret>

{"event": "deployment.starting", "target": "agents-api", "deployment": {"id": "dep_...", "target": "agents-api",
 "state": "running", "started_ms": 1764770000000, "estimate_seconds": 600, "deadline_ms": 1764770600000,
 "live_ms": null, "ended_ms": null, "outcome": null, "version": "v1.4.2"}}
```

The body holds what a read token sees of the window, never its scope, notes, who opened it, or any token.

A 2xx answer is an answer. Any other answer counts as refused at once; a failed connection is tried again
every 2 seconds until the timeout, and then counts as unreachable. At most 64 KB of an answer is read.

When every hook has had its call, the window gets `ready_ms`, and `hooks_failed` names the `hold` hooks that
did not answer 2xx. If the collector restarts while a window waits, the window is made ready 30 seconds past
its longest hook timeout, its calls still pending counted as lost. Each window's `hooks` list says how every
hook answered (`answered`, `refused`, `unreachable` or `lost`, with the status and how long it took), and the
Deployments page shows it on a running window.

DevOpsWatchtower also sends `deployment.live` and `deployment.ended` (with the window's `state` and `outcome`) to
the target's hooks, without waiting and without holding anything, so a service can clear its notice at once
instead of at its next read. Each is tried 3 times and then dropped.

## What the deploy tool does

After opening the window, it waits for ready before it restarts anything:

```sh
curl -H "Authorization: Bearer $WTD" "https://watchtower.example.com/api/v1/deployments/$ID/wait?until=ready&timeout=60s"
```

It carries on when `ready_ms` is set, or `state` is not `running`, and asks again when the wait times out
with neither. If `hooks_failed` is not empty, it stops (ends the window with `outcome: failed`) or carries
on, as its own policy says; DevOpsWatchtower does not run deploys, so it does not stop one. A window for a target
with no hooks is ready the moment it opens, so a deploy tool that always waits works with or without hooks.
A tool that never waits still works, without the guarantee. Read tokens see `ready_ms` too.

## What the service does

- Check the signature: compute HMAC-SHA256 of `<t>.<raw body>` with the secret, compare it with `v1` in
  constant time, and refuse a `t` more than 5 minutes from now. Drop a `Watchtower-Delivery` it has seen.
- Tell its front ends (its own push channel, or the cached state its pages poll), then answer 204.
- A service with several instances behind a load balancer gets one call: the instance that takes it passes
  it on to the others (through the shared database or pub/sub the service already has), so every page
  hears, whichever instance it is connected to. Answer after that, not before.
- Keep reading the windows on a timer as well. A hook can fail; the timer is the fallback.

In Node, for example:

```js
import { createHmac, timingSafeEqual } from 'node:crypto'

function fromWatchtower(secret, signature, rawBody) {
  const parts = Object.fromEntries(signature.split(',').map((p) => p.split('=')))
  if (Math.abs(Date.now() / 1000 - Number(parts.t)) > 300) return false
  const want = createHmac('sha256', secret).update(`${parts.t}.`).update(rawBody).digest()
  const got = Buffer.from(parts.v1 ?? '', 'hex')
  return got.length === want.length && timingSafeEqual(got, want)
}
```

In Go, `Sign` in `internal/deploy/hooks.go` makes the same value; compare with `hmac.Equal`.

## Not done

- A hook cannot ask for more time (such as a `202` with `retry_after`); its timeout is set when it is made.
- A service cannot register its own hook; an admin does, to keep the URL the collector calls under admin
  control.
- A hook cannot be edited; delete it and add another, which gives it a new secret.
