# AGENTS.md: building a project on DevOpsWatchtower

This file is for agents working on a project that DevOpsWatchtower monitors. It sets out the practices such a
project follows. Point an agent at it from the project's own AGENTS.md or CLAUDE.md:

```md
This project is monitored by DevOpsWatchtower. Follow https://github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/blob/main/AGENTS.md
for deploys and for what the front end does while one runs.
```

Agents working on DevOpsWatchtower itself: this file is a contract with the projects built on it. Keep it true
when the deployments API changes.

## Deploys tell the people using the app

A person using the app while its back end deploys should know it is happening and should not lose work to
it. Every project monitored by DevOpsWatchtower does three things:

1. Its deploys go through DevOpsWatchtower deployment windows.
2. Its back end learns of the window and tells its front ends.
3. Its front ends show a notice (a toast or a line over the app) and guard the person's work until the
   deploy is over.

### 1. The deploy opens a window

The deploy tool opens a window before it touches anything, says when the new version is live, and always
closes it, failed or not. Use a deploy token (`watchtower admin deploy-token <name>`), kept in the deploy
tool's secrets. The README's Deployments section has every call; the order is:

1. `POST /api/v1/deployments` with `target`, `scope`, `estimate_seconds` and `version`. Keep the `id`.
2. Wait until front ends have heard of it, before anything restarts:
   `GET .../wait?until=ready&timeout=60s`, again until `ready_ms` is set or `state` is not `running`. With
   deploy hooks (below), that is when the services have answered; without any, the window is ready at once,
   so also wait one of the back end's read intervals (step 2) before restarting. If `hooks_failed` is not
   empty, stop (step 5, `failed`) or go on, as the project decides.
3. Deploy. If it runs long, `POST .../extend` before the deadline; an expired window emails everyone.
4. `POST .../live` once the new version answers its health check.
5. `POST .../done` with `outcome` `succeeded` or `failed`, in a `finally` (or a trap), so a failed deploy
   still closes its window.

A deploy done by hand follows the same steps. Never restart a production service outside a window.

### 2. The back end hears of the window and tells its front ends

The back end, not the browser, reads DevOpsWatchtower:

- Make a read token kept to the deployments of the app's own target:
  `watchtower admin read-token <app>-web --scopes deployments --targets <target>`. It can read only that
  target's windows and change nothing. Keep it in the back end's secrets, like any other credential.
- Read `GET /api/v1/deployments?target=<target>&state=running` on a timer (every 15 to 30 seconds is plenty),
  once for the whole server, not once per page. Cache the answer and give every page the cached copy.
- Give front ends only what they need: whether a deploy runs, when it started, and its `deadline_ms`. Never
  the token, the window id or its notes.
- Send it to pages the way the app already pushes updates (server-sent events or a WebSocket), or answer it
  on a small route the page polls (`GET /api/<...>/upgrade`), which only signed-in people can read if the
  app has sign-in.
- If DevOpsWatchtower cannot be read, say "no deploy" and log it once, not on every read. A DevOpsWatchtower outage must
  never take the app down or show people a false notice.
- Register a deploy hook as well (below), so the back end hears at once and the deploy waits for it. Keep
  the timer: it is the fallback when a hook call fails.
- The back end stops while it restarts, so the page must have heard of the window before then. That is why
  the deploy waits after opening it (step 1.2), and why the page keeps what it heard until the deadline
  (step 3) rather than until the back end answers again.

**A front end never calls an authenticated DevOpsWatchtower endpoint itself**, unless it can keep the credential
secret, which a browser page or a shipped mobile or desktop app cannot: anything it holds, its users can
read. A read token in a page is a token in public. Go through the app's own back end, which holds the token
and checks the person's own session.

### 3. The front end tells the person and guards their work

While the back end says a deploy runs:

- **Show a notice.** A toast or a slim line over the app, `role="status"`, that does not block the page:
  "The server is being upgraded. It should be back by 3:40 PM." Use the window's deadline for the time.
  Keep it until the deadline passes or the back end says no deploy runs, whichever comes first, even when
  reads fail in between (the back end is restarting). Show it once per window; don't stack toasts.
- **Expect failed requests.** A request that fails while the notice shows is the restart's. Do not show its
  error, sign the person out on a 401 or 502, or clear what they were working on. Say it will be retried.
- **Never drop what the person typed.** Keep drafts of forms and editors in local storage (IndexedDB or
  localStorage) as they type, at all times, not only during a deploy. Restore them after a reload.
- **Hold writes rather than lose them.** Queue saves made during the window and send them once the back end
  answers again. Give each write an idempotency key, so a write that did reach the old version is not done
  twice. If the app cannot queue a kind of write, disable its button with the notice's reason instead of
  letting it fail.
- **Warn before long or irreversible actions.** Large uploads, payments, sends and deletes: disable them, or
  ask first ("A deploy is running; this may fail. Go ahead?").
- **Don't reload under the person.** When the deploy ends with a new front end, offer a reload ("A new
  version is ready. Reload"); never reload by itself while there is unsaved work. A `beforeunload` guard
  covers unsaved drafts.
- **Clear it when it's over.** Remove the notice, send queued writes, and re-fetch what is on screen.

Test it: run the front end against the back end, open a window with a test deploy token (or a fake
DevOpsWatchtower in tests), stop the back end, and check the notice shows, a draft survives a reload, a queued save
lands once after the back end returns, and nothing shows an error.

### The back end itself

- Shut down gracefully: stop taking new requests, finish those in flight, then exit. Roll instances one at
  a time where the platform allows.
- Make write routes idempotent (step 3) so retries are safe.
- Keep database migrations backward compatible for one release, since old and new versions run side by side
  during a roll.

## Deploy hooks

Polling has a gap: the deploy cannot know that front ends have heard. A deploy hook closes it. An admin
registers the back end's hook URL for its target (Settings > Deploy hooks, or `watchtower admin deploy-hook
<target> --url https://app.example.com/hooks/watchtower`), and keeps the secret it is given in the back end's
secrets. When a window opens, DevOpsWatchtower posts `deployment.starting` to it, and the window is not ready until
the back end answers 2xx or the hook's timeout passes; the deploy tool waits for ready (step 1.2).

The back end's hook route:

- Checks `Watchtower-Signature` with the secret, refuses a stale timestamp, and drops a repeated
  `Watchtower-Delivery`. `docs/deploy-hooks.md` has the check, with an example.
- Tells its front ends, through every instance if there are several, then answers 204. Answer only once
  they have been told, and well inside the hook's timeout.
- Takes `deployment.live` and `deployment.ended` too, to clear the notice at once.
- Needs no session: the signature is its credential. It is a back-end route, never one a page calls.

Hooks are called over HTTPS at public addresses only, unless the collector runs with
`--deploy-hooks-private`.
