<div align="center">

<img width="160" src="./img/onejob.svg" alt="onejob logo: a ticket with the number 1">

# onejob

**Every VM has one job.**

[![GitHub Release](https://img.shields.io/github/v/release/jimeh/onejob?logo=github&label=Release)](https://github.com/jimeh/onejob/releases/latest)
[![CI](https://img.shields.io/github/actions/workflow/status/jimeh/onejob/ci.yml?branch=main&logo=github&label=CI)](https://github.com/jimeh/onejob/actions/workflows/ci.yml)
[![GitHub Issues](https://img.shields.io/github/issues/jimeh/onejob?logo=github&label=Issues)](https://github.com/jimeh/onejob/issues)
[![GitHub Pull Requests](https://img.shields.io/github/issues-pr/jimeh/onejob?logo=github&label=PRs)](https://github.com/jimeh/onejob/pulls)
[![License](https://img.shields.io/github/license/jimeh/onejob?label=License)](https://github.com/jimeh/onejob/blob/main/LICENSE)

</div>

onejob is a small daemon that creates a fresh virtual machine for each CI job,
and deletes it when the job is done. It runs jobs of GitHub Actions on virtual
machines at [Krystal Cloud](https://krystal.io/cloud). This is what it says
while two jobs run and a machine boots for a third one:

```console
$ onejob status --config onejob.yaml
onejob is running since 3h12m

COMPUTE  MACHINES  STATE
london   3 of 8    ok

RUNNER SET   WAITING  RUNNING  IDLE  QUEUES
linux        1        2        0     2 of 2 connected
linux-large  0        0        0     2 of 2 connected

MACHINE                                RUNNER SET  QUEUE       STATE    AGE
onejob-mceykteu-bumhrtjg-q5c6jxe4sm3u  linux       octo/alpha  running  6m
onejob-mceykteu-bumhrtjg-k4w2mzq7hd5x  linux       octo/beta   running  2m
onejob-mceykteu-bumhrtjg-b7rt3ynvp2ga  linux       -           booting  40s

PROBLEMS
  none
```

> **Status:** early development. Settings can still change between versions.

## Goals

- **Clean:** a machine runs one job and is never reused.
- **Shared:** many repositories draw on one pool of machines, those of a GitHub
  organization as well as private ones of a personal account.
- **Cheap:** with no idle machines configured, nothing runs between jobs except
  the daemon. You set how many machines may exist at a time.
- **Simple:** one binary and one config file. No Kubernetes, database, web UI or
  public endpoint.

The price of a fresh machine is time: a job waits about 3 minutes until its
machine is ready. Idle machines avoid that, and cost money all the time.

## Get started

You need a GitHub account or organization, an organization at Krystal Cloud, and
a computer with Linux or macOS that is always on and has a fixed public IPv4
address.

- [Setup](docs/setup.md) goes from nothing to a running daemon. It installs a
  [release](https://github.com/jimeh/onejob/releases), or builds onejob from
  source.
- [Operations](docs/operations.md) is about a running onejob: its status,
  changes of the config, updates and problems.
- [Configuration](docs/configuration.md) describes every setting. There are
  complete examples in [YAML](docs/examples/onejob.yaml) and
  [TOML](docs/examples/onejob.toml).
- [Disk templates](docs/disk-templates.md) describes how new machines can start
  faster.
- [Design](docs/design.md) explains how onejob works and why.

These are the commands:

```sh
onejob check --config onejob.yaml  # Check the config, without any request.
onejob run --config onejob.yaml    # Run the daemon.
onejob status --config onejob.yaml # Show what the daemon does, and why jobs wait.
onejob template-script --config onejob.yaml --jobs personal --runner-set linux
                                   # Print a script that prepares a disk template.
onejob version                     # Show the version.
onejob help                        # Show all commands and options.
```

## Providers

onejob separates where jobs come from, where they run, and how it reaches the
machines, so that other services can be added:

| Kind    | First provider                       |
| ------- | ------------------------------------ |
| Jobs    | GitHub Actions, as runner scale sets |
| Compute | Krystal Cloud, as virtual machines   |
| Access  | SSH                                  |

There can be several compute configs at once. If one is full or does not work,
jobs run on the next one. [Adding a provider](docs/design.md#adding-a-provider)
has the interfaces and their rules.

## Development

Requires [mise](https://mise.jdx.dev), which installs everything else.

```sh
mise run setup  # Install the tools and git hooks.
mise run check  # Run everything that CI runs.
mise run build  # Build bin/onejob.
```

The title of a pull request must be a
[conventional commit](https://www.conventionalcommits.org), because versions and
the changelog come from it. [Releasing](docs/releasing.md) describes how a
release is made.

The tests of the SSH provider run small machines in Docker containers, and those
of the scripts for GitHub run in a container too. Without Docker they are
skipped, except in CI.

## License

[MIT](LICENSE). The archives of a release also have the licenses of the software
that is compiled into the program, in `THIRD_PARTY_LICENSES.txt`.
