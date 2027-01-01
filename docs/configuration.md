# Configuration

onejob has one config file in YAML or TOML. The name of the file decides which:
it must end in `.yaml`, `.yml` or `.toml`. Both have the same structure and the
same names:

- [examples/onejob.yaml](examples/onejob.yaml)
- [examples/onejob.toml](examples/onejob.toml)

Check a config without running it. This works offline and next to a running
onejob:

```sh
onejob check --config onejob.yaml
```

For now, onejob reads the config and the files that it names only when it
starts.

## Format

- Unknown settings are errors, and upper and lower case differ.
- Durations are text with a unit, such as `"10m"` or `"1h30m"`. A number without
  a unit is an error.
- Relative paths start at the directory of the config file.
- Some names are up to you: those of compute configs, variants, jobs providers
  and runner sets. In YAML, put a name that looks like a number in quotes.
- Aliases and merges of YAML are not supported.
- The names of compute configs, jobs providers and runner sets are part of the
  names of the machines. Renaming one is the same as removing it, so read
  [what happens then](design.md#restart) first.

Errors never show a secret setting, a value of the wrong type or the path of a
secret file that cannot be opened. If the syntax is wrong, the error only has
the line. Names, repositories and images can be in an error, as they are in the
log. A private key as a name or in a setting for something else is an error that
does not show it, and so is every other text with a line break.

## Editors

[onejob.schema.json](onejob.schema.json) is a JSON Schema for both formats. With
it, an editor completes and describes the settings, and marks mistakes while you
type. A comment in the first line of the config turns it on, as in both
examples.

For YAML, in editors that use the
[YAML language server](https://github.com/redhat-developer/yaml-language-server),
such as VS Code with the YAML extension of Red Hat:

```yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/jimeh/onejob/main/docs/onejob.schema.json
```

For TOML, in editors that use [Taplo](https://taplo.tamasfe.dev), such as VS
Code with Even Better TOML:

```toml
#:schema https://raw.githubusercontent.com/jimeh/onejob/main/docs/onejob.schema.json
```

A setting with the name `$schema` is an error, like every unknown setting.

The schema does not know every rule. For example, it accepts a target with a
variant that does not exist. Only `onejob check` says whether a config is valid.

In YAML, write whole numbers as plain digits. onejob also reads `1_000`, for
example, but the YAML language server takes that for text and marks it.

The messages of Taplo can quote a whole table, with a secret that is in it. Keep
secrets in files if you use it where others see its output, such as in CI.

## Secrets

There are three secrets: the SSH key, the token for Krystal and the private key
of the GitHub App. Each can be in a file of its own or in the config:

| In a file (recommended)             | In the config                  |
| ----------------------------------- | ------------------------------ |
| `ssh.key_file`                      | `ssh.key`                      |
| `compute.NAME.krystal.token_file`   | `compute.NAME.krystal.token`   |
| `jobs.NAME.github.private_key_file` | `jobs.NAME.github.private_key` |

Exactly one of both is required. With files, you can show the config to others,
and the [lock](design.md#daemon) against a second process does not depend on how
your editor saves the config.

Only the user of onejob should have access to a file with a secret, so its mode
should be `0600`. `0640` is fine too, if onejob runs as a user of its own that
reads the file through its group. onejob logs a warning if others have any
access or if the group can change the file. That includes the config, if it has
a secret.

## `ssh`

How onejob reaches the machines. Required.

| Setting           | Default  | Meaning                                                              |
| ----------------- | -------- | -------------------------------------------------------------------- |
| `key_file`, `key` | required | A private Ed25519 key in the format of OpenSSH, without a passphrase |
| `allowed_sources` | required | The addresses from which onejob reaches the machines, as prefixes    |
| `port`            | `22`     | The port of the SSH server on the machines                           |

onejob does not create the key. [Setup](setup.md#ssh-key) shows how to do it,
and why you must not replace it while there are machines.

The firewall of each machine only lets `allowed_sources` in. They are the
addresses that the machines see, so after any address translation. onejob
reaches machines at Krystal over IPv4, so there must be an IPv4 prefix, such as
`203.0.113.10/32`. The security group that onejob creates at Krystal lets the
same addresses in. If you set `group`, your security group must do that.

onejob opens `port` in the firewall of the machine, but does not make the SSH
server listen on it. Only change it if your disk template does that.

## `pool`

When machines are replaced. The whole table is optional.

| Setting         | Default | Meaning                                                 |
| --------------- | ------- | ------------------------------------------------------- |
| `ready_timeout` | `10m`   | How long a new machine may take to become ready         |
| `max_idle`      | `4h`    | The age at which a machine without a job is replaced    |
| `max_lifetime`  | `12h`   | The age at which every machine is deleted, even at work |

- A machine is usually ready after about 3 minutes, but it took more than 7 when
  the servers with the packages of Ubuntu were slow. If `ready_timeout` is
  shorter than that, onejob replaces machines forever and no job runs. The same
  time also says how long a target or a queue that failed may not take places
  from others. After half of it, onejob warns about a machine that it cannot
  reach.
- `max_lifetime` interrupts jobs. A lower value also applies to machines that
  exist already, so onejob can end jobs that run right after it starts. It must
  be longer than `max_idle`. A job that starts at once has at least the
  difference between both.

## `compute`

The places where machines are created. Each has a name of your choice, and at
least one is required.

| Setting   | Default  | Meaning                                           |
| --------- | -------- | ------------------------------------------------- |
| `max`     | required | How many of its machines may exist at a time      |
| `krystal` | required | The settings of Krystal Cloud, as described below |

Each machine runs one job, so `max` also limits the jobs that run at the same
time, and what they can cost. Machines count until they are deleted.

### `compute.NAME.krystal`

| Setting               | Default  | Meaning                                                         |
| --------------------- | -------- | --------------------------------------------------------------- |
| `token_file`, `token` | required | A token for the API                                             |
| `organization`        | required | The ID of the organization                                      |
| `group`               | none     | The ID of a virtual machine group of your own                   |
| `data_center`         | required | The permalink of the data center, such as `uk-lon-01`           |
| `network`             | required | The permalink of its public network, such as `uk-lon-01-public` |
| `variants`            | none     | The kinds of machines, each with a name of your choice          |

Each variant needs a `package`, which is the permalink of a size, and a
`disk_template`, which is the permalink of an Ubuntu 24.04 template.

[Setup](setup.md#krystal-cloud) says which scopes the token needs and how to
find the IDs and permalinks.

Without `group`, onejob creates a virtual machine group and a security group
itself. With it, onejob uses that group and never changes it. Read
[Groups at Krystal](setup.md#groups-at-krystal) before you add, change or remove
it while there are machines.

### Several compute configs

There can be several, also in the same organization. Two of them must never have
the same `group`.

To remove one, first remove it from all runner sets and wait until its machines
are gone. Otherwise they stay and cost money, because nothing deletes them. See
[Removing a compute config](design.md#removing-a-compute-config). The last one
can be emptied with `jobs: {}`, which is `jobs = {}` in TOML. Leaving `jobs` out
is an error.

## `jobs`

Where the jobs come from. Each jobs provider has a name of your choice.

| Setting       | Default  | Meaning                                            |
| ------------- | -------- | -------------------------------------------------- |
| `github`      | required | The settings of GitHub Actions, as described below |
| `runner_sets` | required | The runners that workflows can ask for, by name    |

### `jobs.NAME.github`

One installation of a GitHub App, which covers the repositories of one account.
For another account, add another jobs provider.

| Setting                           | Default  | Meaning                                                |
| --------------------------------- | -------- | ------------------------------------------------------ |
| `client_id`                       | required | The client ID of the App                               |
| `installation_id`                 | required | The ID of its installation, as a number                |
| `private_key_file`, `private_key` | required | A private key of the App                               |
| `repositories`                    | required | The repositories to serve, such as `octo/alpha`        |
| `discover`                        | `false`  | Serve all repositories of the installation             |
| `discover_public`                 | `false`  | Let `discover` serve public repositories too           |
| `discover_interval`               | `90s`    | How often `discover` asks for the list, at least `10s` |

Prefer `repositories` over `discover`:

- `discover` is not well suited for many repositories. Each one needs its own
  connections for each runner set, even if it never has a job, and it takes
  longer until all of them are served.
  [Growth and limits of GitHub](design.md#growth-and-limits-of-github) has the
  numbers.
- With `discover`, `repositories` is optional. It then only makes a difference
  for public repositories, which are served if they are in that list. Everyone
  can propose a change to a public repository, and its workflow may then run on
  your machines. `discover_public` allows that for all of them.
- Only turn `discover` on or off while no machines are left, because it changes
  the names by which onejob finds the queue of a machine.
- The other two settings are errors without `discover`, because they would have
  no effect.

### `jobs.NAME.runner_sets.NAME`

The name is what workflows use in `runs-on`.

| Setting   | Default                          | Meaning                                          |
| --------- | -------------------------------- | ------------------------------------------------ |
| `image`   | `ghcr.io/krystal/actions-runner` | The container image of the runner                |
| `min`     | `0`                              | How many idle machines to keep ready             |
| `max`     | no limit of its own              | How many machines of the runner set may exist    |
| `targets` | required                         | Where to create its machines, the best one first |

Each target has the name of a compute config in `compute`, and one of its
variants in `variant`. The order matters: onejob uses the first target that has
room and works, and goes on to the next one otherwise. See
[Choosing a target](design.md#choosing-a-target).

Without a `max`, only the compute configs limit the runner set. A `max` of 0 is
an error. `min` cannot be higher than the machines that the limits allow.

[Setup of a machine](design.md#setup-of-a-machine) says what an image needs.
