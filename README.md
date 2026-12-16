<div align="center">

# Trireme

Cloud machines for your job queue, only while it needs them.

[![CI](https://github.com/zarpay/trireme/actions/workflows/check.yml/badge.svg)](https://github.com/zarpay/trireme/actions/workflows/check.yml)

</div>

## What's this?

When jobs wait in [Takt](https://github.com/crmne/takt) and none of your machines has room for them, Trireme starts a cloud machine of the right size and adds it to Takt. When the work is done, it removes the machine again. Takt does not change; it sees ordinary machines.

[Boat](https://boat.dev) is the first cloud provider.

Trireme is at an early stage. Today it builds the catalogue: the machine types each provider offers, with their size, price and whether your plan allows them. It also watches Takt and says which machine it would launch for work that waits, but it does not launch machines yet.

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

Trireme signs in to Boat as you. It reads the sign-in of the `boat` CLI (run `boat login` once), or `BOAT_API_KEY` if it is set. It never writes Boat's own config.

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

This reads Takt's waiting work every 5 seconds. Work that Takt says waits only for room, or that has waited 10 seconds, needs a new machine. For that work, Trireme picks the cheapest machine type that fits it and records what it would launch. It launches nothing. Without `--dry-run`, `serve` refuses to start for now. It needs a tested version of Takt (0.1.6, with a 0.1.2 coordinator) and says so if yours differs.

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
