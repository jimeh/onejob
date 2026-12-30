# onejob

Every VM has one job. onejob is a small daemon that creates a fresh virtual
machine for each CI job, and deletes it when the job is done.

> **Status:** early development. The machine pool, the provider interfaces, the
> provider for GitHub Actions, access over SSH and the driver for Krystal Cloud
> exist, but there is no daemon to run yet.

## Goals

- **Clean:** a machine runs one job and is never reused.
- **Shared:** many repositories draw on one pool of machines, including private
  repositories of a personal GitHub account.
- **Cheap:** with no idle machines configured, nothing runs between jobs except
  the daemon.
- **Simple:** one binary and one config file. No Kubernetes, database, web UI or
  public endpoint.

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
```

The tests of the SSH provider run small machines in Docker containers, and those
of the scripts for GitHub run in a container too. Without Docker they are
skipped, except in CI.

## License

[MIT](LICENSE)
