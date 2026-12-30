# onejob

Every VM has one job. onejob is a small daemon that creates a fresh virtual
machine for each CI job, and deletes it when the job is done.

> **Status:** design stage. The provider interfaces exist, but there is no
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

onejob separates where jobs come from and where they run:

| Kind    | First provider                       | Interface                                         |
| ------- | ------------------------------------ | ------------------------------------------------- |
| Jobs    | GitHub Actions, as runner scale sets | [`jobs.Provider`](internal/jobs/jobs.go)          |
| Compute | Krystal Cloud                        | [`compute.Provider`](internal/compute/compute.go) |

See [docs/design.md](docs/design.md) for how they work together.

## Development

Requires [mise](https://mise.jdx.dev), which installs everything else.

```sh
mise run setup  # Install the tools and git hooks.
mise run check  # Run everything that CI runs.
```

## License

[MIT](LICENSE)
