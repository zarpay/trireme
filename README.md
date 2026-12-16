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

There is no release yet. Build it from a checkout with `go install ./cmd/trireme`.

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

Trireme launches at most 3 machines. Set `machines.max` to change that:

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

Trireme signs in to Boat as you. It reads the sign-in of the `boat` CLI (run `boat login` once), or `BOAT_API_KEY` if it is set. It never writes Boat's own config. It also needs the `boat` CLI, on your `PATH` or in `~/.ascii/bin`, for SSH and for the forward that connects each machine to Takt, which Boat's API does not offer.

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
trireme serve --dry-run
```

This reads Takt's waiting work every 5 seconds. Work that Takt says waits only for room, or that has waited 10 seconds, needs a new machine. For that work, Trireme picks the cheapest machine type that fits it and records what it would launch. It launches nothing. `serve` needs a tested version of Takt (0.1.6, with a 0.1.2 coordinator) and says so if yours differs.

```sh
trireme serve
```

Without `--dry-run`, Trireme launches the machine. It starts it from Boat's base image and labels it with `trireme.user` and `trireme.host`. It runs `boat forward --reverse` for the machine, so the machine reaches the coordinator on port 7743 with no tailnet and no open port, and starts the forward again when it exits or when the machine stops reaching the coordinator through it. Then it runs Takt's join line on the machine, and the waiting work runs there. While a machine launches and joins, Trireme counts it for the work it was launched for, so the work gets one machine, not one per pass.

If a launch or a join fails, Trireme takes the machine out of Takt and deletes it at once. It then waits before it tries that provider and type again: 1 minute after the first failure, then 2, 4 and so on, up to 30 minutes. A machine that joins resets the wait.

A machine is idle when it runs no job. Its idle time starts when its last job ended, from Takt's recent jobs or from what Trireme saw itself, whichever is later. When it reaches `machines.retire_idle_after`, Trireme turns jobs off for the machine in Takt, removes it from Takt and deletes it at Boat. It never retires a machine that runs a job. If Takt gave the machine a job just before jobs went off, Takt puts that job back in the queue; Trireme then turns jobs on again and keeps the machine.

On every pass, Trireme compares its records with Boat and with Takt:

- A machine deleted at Boat by hand drops out of the records.
- A machine removed from Takt with `takt remove` cannot join again, so Trireme deletes it at Boat.
- A machine with Trireme's labels but no record, for example after the records were lost, is retired once it runs no job. Trireme does not know how it was set up, and a new machine for waiting work takes about a minute.
- A machine that is offline in Takt for 2 minutes gets its forward started again. If it is still offline 2 minutes later, Trireme retires it.

Trireme acts only on machines with its own `trireme.user` and `trireme.host` labels. When it starts again, it connects its ready machines again and deletes those it left halfway through a launch or a retirement.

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

Trireme keeps its records in `~/.local/state/trireme/trireme.db`, so decisions survive a restart.

## Development

```sh
mise install     # Go, hk and the pre-commit hook
mise run check   # Format, vet and test
mise run build   # Build ./trireme
```

The tests run against fakes. One test launches a real `small` Boat machine, adds it to your local Takt coordinator and deletes it again. It costs a few cents and runs only when you ask for it:

```sh
TRIREME_LIVE=1 TRIREME_LIVE_BOAT_ORG=ZAR go test -run TestLive ./internal/provider/boat/
```
