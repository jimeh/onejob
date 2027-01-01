# onejob

Daemon that runs each CI job on a fresh virtual machine and then deletes it.
[docs/design.md](docs/design.md) is the source of truth for its behavior. Update
it in the same change when behavior or a provider interface changes.

## Boundaries

- `internal/jobs`, `internal/compute` and `internal/access` define the provider
  interfaces. Nothing specific to GitHub, Krystal or another service belongs in
  them, or in `internal/pool`.
- `internal/compute/vm` is the layer for virtual machines. User data, addresses
  and SSH belong there and in `internal/access`, never in `internal/pool` or the
  interface in `internal/compute`.
- An implementation gets its own package below the interface it implements, such
  as `internal/compute/vm/krystal` for a driver of virtual machines. They never
  import each other.
- Before changing an interface, check that a CI system that is polled, such as
  GitLab, another cloud, or Kubernetes pods could still implement it.
- A change of a setting changes `internal/config`, `docs/onejob.schema.json` and
  `docs/configuration.md` together. Tests only compare the first two.

## Hazards

- A bug here can delete the wrong machines or leave some running that cost
  money. Check every change to creating, listing or deleting machines against
  the rules in the design.
- Tests must not need real credentials. Never run code against a real Krystal or
  GitHub account unless the user asked for it.
- Runner scripts contain credentials. Never log them or pass them as arguments.
- The test machines in `internal/access/ssh` are containers with systemd and
  `CAP_NET_ADMIN`. Never run them with `--privileged` or the network of the
  host, and never use `/proc/sysrq-trigger` in code that runs on a machine. Each
  of them can affect the host.
- `/var/lib/onejob` on a machine, the way its host key is derived, the format of
  its name and of the installation tag in `internal/compute/name.go`, and the
  annotations and group names at Krystal must stay compatible, because a new
  version finds machines and groups of an older one.
- CI for this repository stays on GitHub-hosted runners.
- Merging the pull request of release-please publishes a release. Never do that,
  and never make a tag or change a release, unless the user asked for it.
- The title of a pull request decides the next version and is its line in the
  changelog. See [docs/releasing.md](docs/releasing.md).

## Commands

- `mise run setup` installs the tools and git hooks.
- `mise run check` runs everything that CI runs, except for the build of a
  release. Run it before handing off.
- `mise run release:snapshot` builds the files of a release into `dist/` and
  publishes nothing. Run it after a change of `.goreleaser.yaml`.
- `mise run format` formats all files.

`mise.toml` limits tools to a major version and `mise.lock` pins the exact one.
Commit both.
