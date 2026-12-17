<div align="center">

# Trireme

Cloud machines for your job queue, only while it needs them.

[![CI](https://github.com/zarpay/trireme/actions/workflows/check.yml/badge.svg)](https://github.com/zarpay/trireme/actions/workflows/check.yml)

</div>

## What's this?

When jobs wait in [Takt](https://github.com/crmne/takt) and none of your machines has room for them, Trireme starts a cloud machine of the right size and adds it to Takt. When the work is done, it removes the machine again. Takt does not change; it sees ordinary machines.

[Boat](https://boat.dev) is the first cloud provider.

Trireme is at an early stage. It builds the catalogue: the machine types Boat offers, with their size, price and whether your plan allows them. It watches Takt, and when work waits that none of your machines can take, it launches a Boat machine and adds it to Takt. When the machine has been idle for an hour, it takes it out of Takt and deletes it.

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

Every 5 seconds, Trireme reads Takt's waiting work. Work that Takt says waits for room, or that has waited 10 seconds, needs a machine. Trireme picks the cheapest machine type that fits and records what it would launch.

```sh
trireme serve
```

Without `--dry-run`, Trireme launches that machine, forwards Takt's coordinator port to it with `boat forward --reverse`, runs the provisioning script and joins it to Takt. The waiting work then runs there. A launch that fails is deleted, and Trireme waits longer before each new try of that type: 1 minute, then 2, 4, up to 30. A launch cut short because Trireme stops is deleted too, but does not count as a failure.

A machine that has run no job for `machines.retire_idle_after` is drained, removed from Takt and deleted. Trireme never removes a machine that runs a job.

Trireme acts only on machines with its own `trireme.user`, `trireme.host` and `trireme.instance` labels. The instance id is random and kept in `~/.local/state/trireme/instance-id`. Boat stops a machine at its TTL; Trireme keeps the TTL of its machines 2 hours ahead, so Boat stops them soon after Trireme dies. A machine Trireme cannot delete for 24 hours is given up and listed in `trireme status`.

A mistake in the config does not stop `trireme serve`. It keeps the TTL of its machines ahead and reports the mistake on each pass until you fix it. When it cannot read Boat's `org` and `environment` at all, such as after a TOML syntax error, it uses the ones from its last start.

Only one `trireme serve` runs at a time.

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

Trireme keeps its records in `~/.local/state/trireme/trireme.db`, so decisions survive a restart. The provisioning logs are there too, so they stay readable after their machine is deleted.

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
