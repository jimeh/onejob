# onejob

Every VM has one job. onejob is a small daemon that creates a fresh virtual
machine for each CI job, and deletes it when the job is done.

> **Status:** early development. onejob runs jobs of GitHub Actions on virtual
> machines at Krystal Cloud. Settings can still change between versions.

## Goals

- **Clean:** a machine runs one job and is never reused.
- **Shared:** many repositories draw on one pool of machines, those of a GitHub
  organization as well as private ones of a personal account.
- **Cheap:** with no idle machines configured, nothing runs between jobs except
  the daemon.
- **Simple:** one binary and one config file. No Kubernetes, database, web UI or
  public endpoint.

## Usage

```sh
onejob check --config onejob.yaml  # Check the config, without any request.
onejob run --config onejob.yaml    # Run the daemon.
onejob status --config onejob.yaml # Show what the daemon does, and why jobs wait.
onejob version                     # Show the version.
```

- [Setup](docs/setup.md) goes from nothing to a running daemon. It installs a
  release, or builds onejob from source.
- [Configuration](docs/configuration.md) describes every setting.
- There are complete examples in [YAML](docs/examples/onejob.yaml) and
  [TOML](docs/examples/onejob.toml).

## Providers

onejob separates where jobs come from, where they run, and how it reaches the
machines:

| Kind    | First provider                       | Interface                                      |
| ------- | ------------------------------------ | ---------------------------------------------- |
| Jobs    | GitHub Actions, as runner scale sets | [`jobs.Provider`](internal/jobs/jobs.go)       |
| Compute | Krystal Cloud, as virtual machines   | [`vm.Driver`](internal/compute/vm/vm.go)       |
| Access  | SSH                                  | [`access.Provider`](internal/access/access.go) |

There can be several compute services at once. If one is full or does not work,
jobs run on the next one. A driver and an access provider together make a
[`compute.Provider`](internal/compute/compute.go), which other kinds of machines
can implement directly.

See [docs/design.md](docs/design.md) for how they work together.

## Development

Requires [mise](https://mise.jdx.dev), which installs everything else.

```sh
mise run setup  # Install the tools and git hooks.
mise run check  # Run everything that CI runs.
mise run build  # Build bin/onejob.
```

The title of a pull request must be a
[conventional commit](https://www.conventionalcommits.org), because versions and
the changelog come from it. [docs/releasing.md](docs/releasing.md) describes how
a release is made.

The tests of the SSH provider run small machines in Docker containers, and those
of the scripts for GitHub run in a container too. Without Docker they are
skipped, except in CI.

## License

[MIT](LICENSE). The archives of a release also have the licenses of the software
that is compiled into the program, in `THIRD_PARTY_LICENSES.txt`.
