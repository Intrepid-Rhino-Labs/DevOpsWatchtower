# Running your own DevOpsWatchtower

A collector is one small Linux machine (1 vCPU and 1 GB is plenty for dozens of hosts) with a public name.
People and agents reach it on port 443; it gets its own certificate from Let's Encrypt. Everything it keeps
is in one directory, `/var/lib/watchtower/collector`: back that up, or put it on a volume that outlives the
machine.

## 1. The collector

You need: a Linux host with systemd (arm64 or amd64), a DNS name pointing at it, and port 443 open to the
people and agents that will use it (and to Let's Encrypt). For email (sign-in links, invites, alarms), an
SMTP server or Amazon SES.

Download the release for your architecture from the
[releases page](https://github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/releases), check it, and install:

```sh
v=v0.14.0 arch=arm64   # or amd64
curl -fsSLO https://github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/releases/download/$v/watchtower_${v}_linux_${arch}.tar.gz
curl -fsSLO https://github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/releases/download/$v/SHA256SUMS
grep " watchtower_${v}_linux_${arch}.tar.gz" SHA256SUMS | sha256sum -c -
tar xzf watchtower_${v}_linux_${arch}.tar.gz && cd watchtower_${v}_linux_${arch}
sudo WATCHTOWER_FLAGS="--origin https://watch.example.com --acme-domain watch.example.com --smtp mail.example.com:587 --smtp-from watchtower@example.com --smtp-user watchtower" \
  WATCHTOWER_COLLECTOR=https://watch.example.com ./install.sh collector
```

`install.sh collector` installs the collector as the `watchtower` service and the agent on the same host
(which watches the collector's own machine). It keeps its flags in `/etc/watchtower/collector.env`. The SMTP
password goes in that file as `WATCHTOWER_SMTP_PASSWORD=...`, never on the command line. With SES instead of
SMTP: `--ses-region us-east-1 --smtp-from watchtower@example.com`, with the host's AWS role allowed to send.

Then make yourself the first admin. This prints a one-time link (15 minutes) that creates your account:

```sh
sudo -u watchtower /usr/local/bin/watchtower admin --data /var/lib/watchtower/collector --origin https://watch.example.com invite you@example.com admin
```

Open it, then add a passkey in Settings → Profile. From then on you sign in with the passkey or an emailed
link, and invite others in Settings → People.

## 2. Hosts

In Settings → Enrollment, make a one-time code (for one host) or a group key (for many, such as an image
or an autoscaling group). On each host, with the agent tarball of the same release:

```sh
sudo WATCHTOWER_COLLECTOR=https://watch.example.com WATCHTOWER_CODE=ABCDE-FGHJK-LMNPQ-RSTUV ./install.sh agent
```

`WATCHTOWER_GROUP_KEY` instead of `WATCHTOWER_CODE` uses a group key; `WATCHTOWER_SOURCE` names the host
(default: its hostname). The agent trades the code for a token that pushes for that host only, and keeps it
in `/var/lib/watchtower-agent/token`. A rebuilt host enrolls again under the same name, and its old
token stops working. A name already in use by another group's host is refused: to move a host to another
group, revoke its token in Settings → Tokens first. It runs as its own unprivileged user; on a host with Docker it joins the
`docker` group to read container numbers.

### Macs

The quickest way: on the Mac, open the dashboard and press **Enroll my Mac** on the Fleet page (or
Settings → Enrollment → Enroll a Mac). It makes a one-time code and shows one command to paste into
Terminal. The command fetches the collector's own installer (`/api/v1/agent/install-macos.sh`), which
downloads the Mac agent for the Mac's chip, checks its SHA-256, installs it and enrolls. The dialog says
when the Mac starts reporting. The collector needs a release with darwin agents (v0.26.0 or later).

By hand:

The `watchtower-agent_<v>_darwin_arm64` tarball (`darwin_amd64` for an Intel Mac) holds the agent,
`install-macos.sh` and its launchd jobs. It runs on macOS 13 and later:

```sh
curl -fsSLO https://github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/releases/download/<v>/watchtower-agent_<v>_darwin_arm64.tar.gz
tar xzf watchtower-agent_<v>_darwin_arm64.tar.gz && cd watchtower-agent_<v>_darwin_arm64
sudo WATCHTOWER_COLLECTOR=https://watch.example.com WATCHTOWER_CODE=ABCDE-FGHJK-LMNPQ-RSTUV ./install-macos.sh
```

It says what the Mac will send before it enrolls: CPU, memory, swap, load, network, disk space, uptime,
battery and sleep, and no process names. `WATCHTOWER_SOURCE` names the Mac (default: its local host name).

- The agent runs as the hidden user `_watchtower` (`/Library/LaunchDaemons/dev.watchtower.agent.plist`),
  at background priority, and restarts itself past 256 MB. Its token and buffer are in
  `/usr/local/var/watchtower-agent`, and its log is `/usr/local/var/log/watchtower-agent.log`, rotated at 1 MB.
- Before the Mac sleeps it says goodbye, so the fleet shows it asleep and no alarm fires. It collects every
  20 s on battery.
- Update from the dashboard works as on Linux, through the root job `dev.watchtower.agent-update`.
- `sudo ./install-macos.sh uninstall` stops it and removes it with its token, buffer, logs and user.

Apps that do not run an agent push JSON with an app token (Settings → Tokens); see the README.

## 3. Alarms and checks

Rules and uptime checks are YAML in a file the collector reads with `--rules /etc/watchtower/rules.yaml`
(add it to `WATCHTOWER_FLAGS`). For example:

```yaml
notify: [ops@example.com]
probes:
  http:
    - {name: site, url: "https://example.com/health", every: 30s, timeout: 10s, expect_status: 200}
rules:
  - {name: host-silent, kind: absence, after: 3m}
  - {name: disk-over-80, kind: threshold, metric: host.fs.used_bytes, divide_by: host.fs.size_bytes, aggregate: max, window: 5m, op: ">", value: 0.8, for: 10m}
  - {name: site-down, kind: probe, probe: site, failures: 6}
  # Only the hosts in group servers: check hosts that kill containers on purpose stay out.
  - {name: container-restarting, kind: increase, groups: [servers], metric: container.restarts, window: 10m, op: ">", value: 2}
```

`groups` limits any rule but a probe to the sources enrolled in those groups; without it a rule watches
every source. `exclude_groups` is the other way round: `exclude_groups: [machines]` watches every source but
those in `machines`, so a source in a new group, or in none, is covered. A rule takes one or the other.
`exclude_groups` needs a release after v0.28.0. An older collector does not start on rules that have it, so
upgrade the collector before you use it. A silenced alarm still shows on the alarms page, under Silenced rather than Firing, and sends
no email until the silence ends.

A firing alarm is emailed again every 4 hours. When the mail server does not take an alarm email, the
collector tries it again every minute, only for the addresses it did not reach, and keeps trying after a
restart. It stops after 4 hours, or once the alarm is silenced or the address no longer gets alarms.

The collector reads the file only when it starts, and does not start on rules it refuses. Check a change
before you restart it:

```sh
watchtower --check-rules /etc/watchtower/rules.yaml && sudo systemctl restart watchtower
```

`--check-rules` (after v0.28.0) reads the file as the collector would, says what is wrong and exits: 0
accepted, 1 refused, and 2 from a release without the flag. It starts nothing: no checks run, no AWS calls
and no email. It can't tell whether a group name exists, whether a check's environment variable is set, or,
for an ECS import with no `region`, whether the collector's machine can find its own.

## Names for servers

A source often comes from a hostname, such as `check-ip-172-31-36-241`. To show a clearer name that comes from
the server itself, put it in `/etc/watchtower/display-name` there (or the agent's `--name-file`). Whatever sets
up the server can write it, for example from a cloud tag. Write a new file beside it and `mv` it into place,
owned by root with mode 0644, so the agent never reads half a name:

```sh
echo "Check Bertha" | sudo tee /etc/watchtower/display-name.new > /dev/null
sudo chmod 0644 /etc/watchtower/display-name.new
sudo mv /etc/watchtower/display-name.new /etc/watchtower/display-name
```

This needs an agent and a collector after v0.29.0. Upgrade the collector first: an older one keeps each name as
a metric and doesn't show it.

- **What's allowed:** 1 to 40 characters from `A-Z a-z 0-9`, space, `.`, `_` and `-`. It starts and ends with a
  letter or digit, with no two spaces together. A name that looks like a secret is refused. The agent logs a bad
  name once, without its text, and reports no name.
- **Changes:** the agent reads the file about every minute. An empty or missing file means no name. If the file
  can't be read, the last name the agent read stays. The collector keeps a name while the server is off, until
  30 days after it was last reported.
- **What shows:** the name an admin gave with the pencil, else the server's, else the source. The source is
  always in text beside a server's own name. A name that another source, check or group already goes by isn't
  shown, and the host's page says so. Two servers may report the same name.

**A server's name is only a label.** Anyone with root on the server or its push token can choose it. The collector
never uses it to find, allow, group or match anything. The public status page never shows it. Alarm emails have
it in the body, beside the source, and only the source in the subject. Apps and short-lived tasks (the `apps` and
`computers` groups) can't report one.

## 4. Upgrading

**The collector**: install the new release's tarball the same way. `install.sh` replaces the binaries and
units and keeps the data and tokens; the collector moves its database forward on start.

**Which version runs**: the sidebar and the foot of Settings show the collector's version and the commit it was
built from (`v0.38.0 · 3a656e0`). Without signing in, `curl https://watch.example.com/api/v1/brand` gives both, the
commit in full; `watchtower --version` gives the version on the host.

**Agents**: the collector offers its agents the release it was installed with. When hosts run an older
agent, the fleet page says so, and an admin's **Update** asks them to move: within 10 minutes each agent asks
the root-owned `watchtower-agent-update` service on its host to fetch the release from the collector, check
its SHA-256 and version, put it in place and restart. To update one host by hand:
`sudo /usr/local/bin/watchtower-agent update --collector https://watch.example.com`. Agents installed before v0.14.0 need one
`install.sh agent` run to get the update service.

## 5. Your own name and logo

Put any of these in `/var/lib/watchtower/collector/brand/` (or a directory you pass with `--brand`) and
restart the collector. They are the files DevOpsObserve's brand folder takes, so one folder can serve both.

| File | What it is |
| --- | --- |
| `brand.json` | `{"name": "Acme Monitoring"}`: the name on the sign-in page, in the sidebar, in the tab and on an installed app |
| `logo-light.svg` | the logo for light surfaces: the sign-in pages and the sidebar |
| `logo-dark.svg` | the same for dark surfaces (default: `logo-light`) |
| `icon.svg` | the square icon: the browser tab, the collapsed sidebar and the phone header |
| `apple-touch-icon.png` | 180 px, for a home screen on iOS |
| `icon-192.png`, `icon-512.png` | for an installed app |
| `icon-maskable-512.png` | 512 px, with the artwork inside the central 80% circle |

Anything missing keeps the built-in art, so give every icon size if you give one. Each file is at most 2 MB, and
its type follows its own name: an `icon.png` serves where `icon.svg` is asked for. Folders from before v0.34.0
still work: `logo` is read as `logo-light`, and `mark` or `favicon` as `icon`; `mark-dark` is no longer used.

## 6. Organizations and status pages

With `--orgs`, people can make organizations of their own: each has its own hosts, tokens, rules, alarms and
people, and nobody in one sees another's. Everything from before is the home organization, whose rules stay
in the rules file; every other organization edits its rules in Settings → Rules. `--signup` also lets anyone
make one with a confirmed email address; `--org-max-sources` and `--org-max-series` cap each. `watchtower
admin orgs` lists them, and `--org ID` makes an admin command act in one.

Each organization can publish a status page at `/status/<address>` (Settings → Status page): its
components, incidents, planned maintenance and email subscriptions. With `--org-domain watch.example.com` and a
wildcard DNS record (`*.watch.example.com` pointing at the collector), each organization but the home one
is at its own address, `https://<handle>.watch.example.com`, where its people sign in and its status page
is `/status`; each address gets its own certificate from Let's Encrypt on first visit. The home
organization stays at the collector's own name.

## Flags

`watchtower --help` lists them all. The ones most collectors set:

| Flag | |
| --- | --- |
| `--origin` | the public URL people and agents use |
| `--acme-domain`, `--acme-email` | get and renew a Let's Encrypt certificate for this name |
| `--tls-cert`, `--tls-key` | or serve your own certificate |
| `--smtp`, `--smtp-from`, `--smtp-user` | mail by SMTP (password in `WATCHTOWER_SMTP_PASSWORD`) |
| `--ses-region` | or by Amazon SES with the host's AWS credentials |
| `--rules` | the alarm rules and checks file |
| `--retention` | how long 1 s samples are kept (72h) |
| `--brand` | the brand directory (your own name, logo and icons) |
| `--orgs`, `--signup`, `--org-max-sources`, `--org-max-series` | organizations |
