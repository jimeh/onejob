# onejob

Every VM has one job. onejob is a small daemon that creates a fresh virtual
machine for each CI job, and deletes it when the job is done.

> **Status:** early development. The machine pool, the provider interfaces and
> access over SSH exist, but there are no jobs or compute providers and no
> daemon to run yet.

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

| Kind    | First provider                       | Interface                                         |
| ------- | ------------------------------------ | ------------------------------------------------- |
| Jobs    | GitHub Actions, as runner scale sets | [`jobs.Provider`](internal/jobs/jobs.go)          |
| Compute | Krystal Cloud                        | [`compute.Provider`](internal/compute/compute.go) |
| Access  | SSH                                  | [`access.Provider`](internal/access/access.go)    |

See [docs/design.md](docs/design.md) for how they work together.

## Development

Requires [mise](https://mise.jdx.dev), which installs everything else.

```sh
mise run setup  # Install the tools and git hooks.
mise run check  # Run everything that CI runs.
```

The tests of the SSH provider run small machines in Docker containers. Without
Docker they are skipped, except in CI.

## License

[MIT](LICENSE)
