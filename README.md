<div align="center">

# Trireme

Cloud machines for your job queue, only while it needs them.

[![CI](https://github.com/zarpay/trireme/actions/workflows/check.yml/badge.svg)](https://github.com/zarpay/trireme/actions/workflows/check.yml)

</div>

## What's this?

When jobs wait in [Takt](https://github.com/crmne/takt) and none of your machines has room for them, Trireme starts a cloud machine of the right size and adds it to Takt. When the work is done, it removes the machine again. Takt does not change; it sees ordinary machines.

[Boat](https://boat.dev) is the first cloud provider.

Trireme is at an early stage. Today it builds the catalogue: the machine types each provider offers, with their size, price and whether your plan allows them.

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

## Development

```sh
mise install     # Go, hk and the pre-commit hook
mise run check   # Format, vet and test
mise run build   # Build ./trireme
```
