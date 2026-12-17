<div align="center">

# Trireme

Cloud machines for your job queue, only while it needs them.

[![CI](https://github.com/zarpay/trireme/actions/workflows/check.yml/badge.svg)](https://github.com/zarpay/trireme/actions/workflows/check.yml)

</div>

## What's this?

When jobs wait in [Takt](https://github.com/crmne/takt) and none of your machines has room for them, Trireme starts a cloud machine of the right size and adds it to Takt. When the work is done, it removes the machine again. Takt does not change; it sees ordinary machines.

[Boat](https://boat.dev) is the first cloud provider.

Trireme is at an early stage. It builds the catalogue: the machine types each provider offers, with their size, price and whether your plan allows them. It watches Takt, and when work waits that none of your machines can take, it launches a Boat machine and adds it to Takt. When the machine has been idle for an hour, it takes it out of Takt and deletes it.

## Install

Install Trireme with [mise](https://mise.jdx.dev). The repository is private, so mise needs a GitHub token that can read it. With the GitHub CLI signed in (`gh auth login`), give mise its token:

```sh
export GITHUB_TOKEN="$(gh auth token)"
mise use -g github:zarpay/trireme
```

Without mise, download `trireme` for Linux or macOS from [Releases](https://github.com/zarpay/trireme/releases) and put it on your `PATH`, or build it from a checkout with `go install ./cmd/trireme`.

Trireme needs [Takt](https://github.com/crmne/takt) and the `boat` CLI on the same machine.

## Configure

Trireme reads `~/.config/trireme/config.toml`. The smallest config is one section:

```toml
[providers.boat]
```

Set `org` to use an organization's Boat account instead of your active one:

```toml
[providers.boat]
org = "ZAR"
```

Trireme launches at most 3 machines. Set `machines.max` to change that. A project cannot set it, so a repository cannot lift your limit:

```toml
[machines]
max = 5
```

Trireme retires a machine that has run no job for 60 minutes. Set `machines.retire_idle_after` to change that, and `machines.min` to keep machines up when there is no work. Trireme launches machines of the cheapest type until `min` are up, and never retires one below it. The default `min` is 0:

```toml
[machines]
min = 1
retire_idle_after = "20m"
```

Trireme gives a provisioning script 15 minutes. If it has not finished by then, Trireme deletes the machine, as for a script that fails. Set `machines.provision_timeout` to change that. Joining Takt gets 5 minutes:

```toml
[machines]
provision_timeout = "30m"
```

Trireme names each machine from the `machines.name` template. The default is `trireme-{{user}}-{{rand}}`. A template can use `{{user}}`, `{{host}}`, `{{seq}}` (1 for the first machine Trireme launched, 2 for the next), `{{provider}}`, `{{type}}` and `{{rand}}` (six random letters and digits):

```toml
[machines]
name = "pool-{{host}}-{{seq}}"
```

A name must follow Takt's rule: lowercase letters, digits and `-`, at most 63 characters, and not `local`. Trireme refuses a name that a Takt machine or a Boat machine has already, unless Trireme itself launched and deleted that machine. In Takt, a new machine with a name in use takes that name, and the old machine loses its access. So with a template without `{{rand}}`, work can wait for a free name.

Set `environment` to start Boat machines in a [Boat environment](https://docs.boat.dev/concepts.md) other than your default one:

```toml
[providers.boat]
environment = "takt"
```

### Layers

Like [mise](https://mise.jdx.dev/configuration.html), Trireme reads config in layers, and a deeper layer wins:

1. `/etc/trireme/config.toml`
2. `~/.config/trireme/config.toml` (or `$XDG_CONFIG_HOME/trireme/config.toml`)
3. `trireme.toml` and `trireme.local.toml` in the folder a job was submitted from and every folder above it. An inner folder wins over an outer one, and `trireme.local.toml` wins over the `trireme.toml` beside it. Commit `trireme.toml` with the project; keep `trireme.local.toml` out of git for your own changes.
4. `TRIREME_*` variables in Trireme's environment

Trireme reads the layers again for each waiting job, from the folder Takt says the job came from. A job from a folder without a `trireme.toml`, or from another host, gets the first two layers and the variables. Layers merge one setting at a time: a project that sets only `image` keeps your `provision`.

A project sets only `image` and `provision` of a provider. The rest of a provider's section, such as Boat's `org` and `environment`, is your account, and `machines.max`, `machines.min`, `machines.retire_idle_after` and `machines.provision_timeout` are for the whole pool: set them in the first two layers or in variables, not in a project. Machines that `min` keeps up launch with the config of work from no project.

| Variable | Setting |
| --- | --- |
| `TRIREME_MACHINES_MAX` | `machines.max` |
| `TRIREME_MACHINES_MIN` | `machines.min` |
| `TRIREME_MACHINES_RETIRE_IDLE_AFTER` | `machines.retire_idle_after`, such as `20m` |
| `TRIREME_MACHINES_PROVISION_TIMEOUT` | `machines.provision_timeout`, such as `30m` |
| `TRIREME_MACHINES_NAME` | `machines.name` |
| `TRIREME_PROVIDERS_BOAT_ORG` | `providers.boat.org` |
| `TRIREME_PROVIDERS_BOAT_ENVIRONMENT` | `providers.boat.environment` |
| `TRIREME_PROVIDERS_BOAT_IMAGE` | `providers.boat.image` |
| `TRIREME_PROVIDERS_BOAT_PROVISION` | `providers.boat.provision` |

Any `TRIREME_PROVIDERS_<NAME>_<KEY>` sets `providers.<name>.<key>`, in lowercase.

### Image and provisioning

A project can say what its machines need. `image` is the Boat snapshot a machine launches from; without it, Trireme uses Boat's base image. `provision` is a script that runs on the machine after it launches and before it joins Takt:

```toml
[providers.boat]
image = "devbox-core-takt"
provision = """
# {{config_root}} is the project's folder on your machine, such as /home/you/src/core
setup-mirror --name "$(basename {{config_root}})"
echo "{{machine.name}} is ready"
"""
```

Trireme launches machines for the config of the work that needs them. A machine on its way counts only for work with the same image and script. Takt may still run any job on any machine: a job on a machine without its project's image runs, only slower.

If the script fails, or runs longer than `machines.provision_timeout`, Trireme deletes the machine at once and backs off that provider, type and config, as for a failed launch. It keeps what the script printed, so you can read it after the machine is gone:

```sh
trireme logs trireme-you-x3k
```

### Templates

Config values can use templates, as in [mise](https://mise.jdx.dev/templates.html):

- `{{config_root}}`: the folder of the file that set the value
- `{{env.NAME}}`: the variable `NAME` in Trireme's environment
- `{{machine.name}}`, `{{machine.provider}}`, `{{machine.type}}`: the machine being launched, in `image` and `provision` only

Trireme refuses a template it does not know, or a variable that is not set, and names the file. A job whose project config it refuses waits, and `trireme status` says why. Text such as `{{.Names}}` for `docker --format` is not a template and stays as it is.

### Sign-in

Trireme signs in to Boat as you. It reads the sign-in of the `boat` CLI (run `boat login` once), or `BOAT_API_KEY` if it is set. It never writes Boat's own config. It also needs the `boat` CLI, on your `PATH` or in `~/.ascii/bin`, for SSH and for the forward that connects each machine to Takt, which Boat's API does not offer.

## Start

Try Trireme first without launching anything:

```sh
trireme serve --dry-run
```

This reads Takt's waiting work every 5 seconds. Work that Takt says waits only for room, or that has waited 10 seconds, needs a new machine. For that work, Trireme picks the cheapest machine type that fits it and records what it would launch. It launches nothing. `serve` needs a tested version of Takt (0.1.6 or 0.2.0, with a 0.1.2 or 0.2.0 coordinator) and a running coordinator. If it has neither, it says why, and tries again on every pass.

```sh
trireme serve
```

Without `--dry-run`, Trireme launches the machine. It starts it from the configured image and labels it with `trireme.user`, `trireme.host` and `trireme.instance`. If Boat's answer lacks the labels, Trireme deletes the machine at once. It runs `boat forward --reverse` for the machine, so the machine reaches the coordinator on port 7743 with no tailnet and no open port, and starts the forward again when it exits or when the machine stops reaching the coordinator through it. It runs the provisioning script, if there is one. Then it runs Takt's join line on the machine, and the waiting work runs there. While a machine launches and joins, Trireme counts it for the work it was launched for, so the work gets one machine, not one per pass.

If a launch, the provisioning or a join fails, Trireme takes the machine out of Takt and deletes it at once. A machine that Takt already gave a job stays. The launch, until the machine reaches the coordinator through its forward, gets 15 minutes, and the join 5 minutes; a stage that takes longer fails. It then waits before it tries that provider and type again: 1 minute after the first failure, then 2, 4 and so on, up to 30 minutes. A machine that joins resets the wait. The wait is for each provider, type and config, so one project's broken script does not hold another project's work.

A machine is idle when it runs no job. Its idle time starts when its last job ended, from Takt's recent jobs or from what Trireme saw itself, whichever is later. When it reaches `machines.retire_idle_after`, Trireme reads the machine in Takt again, turns jobs off for it, removes it from Takt and deletes it at Boat. It does the same before it removes a machine for any other reason below, and never removes a machine that runs a job. If Takt gave the machine a job just before jobs went off, Takt puts that job back in the queue; Trireme then turns jobs on again and keeps the machine.

On every pass, Trireme compares its records with Boat and with Takt:

- A machine that Boat's list misses is looked up by its id. If Boat says it is gone or stopped, Trireme deletes what is left of it and drops it from the records.
- A machine removed from Takt with `takt remove` cannot join again, so Trireme deletes it at Boat.
- A machine with Trireme's labels but no record, for example after the records were lost, is retired. Trireme does not know how it was set up, and a new machine for waiting work takes about a minute.
- A machine that is offline in Takt for 2 minutes gets its forward started again. If it is still offline 2 minutes later, Trireme retires it. If it keeps the machine, because Takt still says a job runs there or turning its jobs off fails, it tries again every 15 minutes.

Boat stops a machine at its TTL. Trireme launches each machine with a TTL of a day. Every 5 minutes it moves the TTL of each machine in the pool to 2 hours from now, or twice `machines.retire_idle_after` if that is longer. It does this first in every pass, and also while Takt or its coordinator cannot be used, your config is broken or Boat's list fails; then it uses the machine's id from its records. So Boat does not stop a machine while Trireme runs, and stops it within hours if Trireme dies.

A machine that Trireme could not delete is tried again every minute. Trireme keeps it alive only while Takt says it runs a job, or while Takt cannot be read; otherwise Boat stops it at its TTL. Trireme gives a machine up when it could not delete it for 24 hours, or when it has been offline in Takt for 24 hours: it records an `abandoned` event, stops keeping the machine alive, and no longer acts on it. The machine leaves the pool, and `trireme status` lists it until Boat stops it at its TTL or you delete it by hand; Trireme then drops its record.

Trireme acts only on machines with its own `trireme.user`, `trireme.host` and `trireme.instance` labels. The instance id is random, made on the first `serve`, and kept in `~/.local/state/trireme/instance-id`. It tells apart two Triremes with the same user and host name, such as devboxes made from one snapshot. Keep the file: machines with an older id are no longer Trireme's, and you delete them by hand. Do not copy `~/.local/state/trireme` into an image that other machines start from. Trireme keeps this host's `/etc/machine-id` beside the id, in `host-id`, and refuses to start on a host with another machine id, as a box made from such an image: remove `instance-id`, `host-id` and `trireme.db` there, so that it gets its own id and records. A host without `/etc/machine-id` skips this check.

When it starts again, Trireme connects its ready machines again. A ready machine that it cannot reach yet stays, and the offline path above takes care of it. It deletes the machines it left halfway through a launch. A machine it left joining or draining stays if it runs a job in Takt, and is drained and deleted if it does not.

Only one `trireme serve` runs on the same records. A second one, also with `--dry-run`, stops and names the first one's pid.

If your config breaks or the catalogue is missing, Trireme launches nothing, but still retires idle machines with the last config that worked. If Takt changes to a version Trireme is not tested with, or its coordinator stops, Trireme only keeps its machines alive until that changes.

Run it as a systemd user service, so it starts again after a crash or a reboot:

```sh
trireme service install
```

This writes `~/.config/systemd/user/trireme.service`, which runs `trireme serve`, enables it and starts it. Its log is in the journal:

```sh
journalctl --user -u trireme -f
```

When mise installed Trireme, the service runs it through mise, so it runs the new version after `mise upgrade`. Its `PATH` holds the folders where your shell finds `takt`, `boat`, `git` and `ssh`, and the system's folders. Flags after `--` go to `serve`, such as `trireme service install -- --dry-run`; install again to change them. To set a variable such as `BOAT_API_KEY` or `TRIREME_MACHINES_MAX`, add a drop-in with `systemctl --user edit trireme`.

systemd stops user services when you log out. To keep Trireme running, run `loginctl enable-linger` once.

`trireme service uninstall` stops the service and removes it. `--name` gives the unit another name, and Trireme never replaces a unit it did not write.

## Usage

```sh
trireme catalog refresh
```

This writes the catalogue to `~/.cache/trireme/catalog.json` and prints it:

```
boat  small    2 vCPU   4 GB   $0.018/h  available
boat  default  4 vCPU   8 GB   $0.036/h  available
boat  large    8 vCPU   16 GB  $0.072/h  available
boat  xlarge   16 vCPU  32 GB  $0.200/h  not available: needs the $100/month plan or higher
```

If a refresh fails, Trireme keeps the last good catalogue and tells you what failed.

```sh
trireme machines
```

This lists the machines in the pool:

```
WORKER           PROVIDER  TYPE   STATE  AGE    IDLE   ID
trireme-you-x3k  boat      small  ready  4m12s  1m30s  bx_4hk2m9qa
```

```sh
trireme status
```

This shows the waiting work and the last decisions:

```
Waiting work (last pass at 18:16:38, dry run):

WORK                      NEEDS             WAITING  SOURCE              OUTCOME
20261216-181937-57e247ae  0 cores, 12.0 GB  18s      /home/you/src/core  would launch boat large
20261216-181940-fc0ba7e4  0 cores, 26.0 GB  15s      /home/you/src/core  fits no machine type
```

```sh
trireme logs <machine>
```

This prints what the machine's provisioning script printed, and whether it succeeded.

Trireme keeps its records in `~/.local/state/trireme/trireme.db`, so decisions survive a restart. Its instance id is in `instance-id` beside it, so deleting the database keeps it. The provisioning logs are there too, so they stay readable after their machine is deleted.

## Development

```sh
mise install     # Go, hk, GoReleaser and the pre-commit hook
mise run check   # Format, vet and test
mise run build   # Build ./trireme
```

Push a `vX.Y.Z` tag to publish a release: GoReleaser builds `trireme` for Linux and macOS on amd64 and arm64, with checksums. `mise run release:check` builds the same release into `dist/` without publishing it.

The tests run against fakes. One test launches a real `small` Boat machine, adds it to your local Takt coordinator and deletes it again. It costs a few cents and runs only when you ask for it:

```sh
TRIREME_LIVE=1 TRIREME_LIVE_BOAT_ORG=ZAR go test -run TestLive ./internal/provider/boat/
```
