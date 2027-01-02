# Configuration

This page describes every setting. [Setup](setup.md#config) shows how to write a
first config, and [Operations](operations.md#apply-a-change) how to apply a
change to a running onejob.

onejob has one config file in YAML or TOML. The name of the file decides which:
it must end in `.yaml`, `.yml` or `.toml`. Both have the same structure and the
same names:

- [examples/onejob.yaml](examples/onejob.yaml)
- [examples/onejob.toml](examples/onejob.toml)

It has these tables:

| Table                 | What it is for                                                       |
| --------------------- | -------------------------------------------------------------------- |
| [`ssh`](#ssh)         | How onejob reaches the machines                                      |
| [`pool`](#pool)       | When machines are replaced. Optional                                 |
| [`health`](#health)   | A check over HTTP that says whether onejob works. Optional           |
| [`compute`](#compute) | The places where machines are created, and how many may exist there  |
| [`jobs`](#jobs)       | Where the jobs come from, and the runners that workflows can ask for |

Check a config without running it. This works offline and next to a running
onejob:

```sh
onejob check --config onejob.yaml
```

## Format

- Unknown settings are errors, and upper and lower case differ.
- Durations are text with a unit, such as `"10m"` or `"1h30m"`. A number without
  a unit is an error.
- Relative paths start at the directory of the config file.
- Some names are up to you: those of compute configs, variants, jobs providers
  and runner sets. In YAML, put a name that looks like a number in quotes.
- Aliases and merges of YAML are not supported.
- The names of compute configs, jobs providers and runner sets are part of the
  names of the machines. Renaming one is the same as removing it and adding
  another one, so read [Apply a change](operations.md#apply-a-change) first.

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

These addresses have the schema of the newest source code. For that of a
release, put its tag in place of `main`, such as `v0.1.0`. A setting with the
name `$schema` is an error, like every unknown setting.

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

To replace the token or the key of the App, change the file or the setting and
[apply the change](operations.md#apply-a-change). Do this before you delete the
old one at Krystal or GitHub. The SSH key must
[stay the same](setup.md#ssh-key).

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
`203.0.113.10/32`. The address of a longer range must be its first one, such as
`203.0.113.0/24`. The security group that onejob creates at Krystal lets the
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
  exist already, so onejob can end jobs right after you apply it. It must be
  longer than `max_idle`. A job that starts at once has at least the difference
  between both.

## `health`

An optional check over HTTP that says whether onejob works. Without this table,
onejob does not listen on any address.

| Setting   | Default  | Meaning                                             |
| --------- | -------- | --------------------------------------------------- |
| `address` | required | An IP address with a port, such as `127.0.0.1:9180` |

It answers with 200 or 503, and nothing else about onejob:

- `/livez` fails if onejob hangs. A supervisor can then start it again.
- `/readyz` also fails if onejob has had no connection to a service that it
  needs for 5 minutes. Use it for an alert, but not for a restart, which would
  not help.

There is no password and no encryption. Everyone who can reach the address can
ask, and could also keep it so busy that a supervisor restarts onejob. So use
`127.0.0.1` or `[::1]` if you can. `0.0.0.0` listens on all IPv4 addresses, and
`[::]` on all IPv6 addresses. Host names are an error.

If onejob cannot listen there, it logs an error, runs on and tries again. See
[Health check](design.md#health-check) for what each of them covers.

## `compute`

The places where machines are created. Each has a name of your choice, and at
least one is required.

| Setting   | Default  | Meaning                                           |
| --------- | -------- | ------------------------------------------------- |
| `max`     | required | How many of its machines may exist at a time      |
| `krystal` | required | The settings of Krystal Cloud, as described below |

Each machine runs one job, so `max` also limits the jobs that run at the same
time, and what they can cost. Machines count until they are deleted.

A `max` of 0 [pauses](operations.md#pause-a-compute-config) the compute config.
The settings at Krystal are still checked, so you can also add a new compute
config with a `max` of 0 to check them first.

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
[Disk templates](disk-templates.md) describes how to make one with which
machines start faster.

[Setup](setup.md#krystal-cloud) says which scopes the token needs and how to
find the IDs and permalinks.

Without `group`, onejob creates a virtual machine group and a security group
itself. With it, onejob uses that group and never changes it. Read
[Groups at Krystal](setup.md#groups-at-krystal) before you add, change or remove
it while there are machines.

### Several compute configs

There can be several, also in the same organization. Two of them must never have
the same `group`.

Before you remove one, set its `max` to 0 and wait until it is empty. Otherwise
machines can stay that nothing deletes and that cost money.
[Remove a compute config](operations.md#remove-a-compute-config) has the steps.

## `jobs`

Where the jobs come from. Each jobs provider has a name of your choice.

| Setting       | Default  | Meaning                                            |
| ------------- | -------- | -------------------------------------------------- |
| `github`      | required | The settings of GitHub Actions, as described below |
| `runner_sets` | required | The runners that workflows can ask for, by name    |

### `jobs.NAME.github`

A GitHub App and what it serves. onejob finds the installation of the App by the
names in these settings, so there is none for its ID.

| Setting                           | Default     | Meaning                                                 |
| --------------------------------- | ----------- | ------------------------------------------------------- |
| `client_id`                       | required    | The client ID of the App                                |
| `private_key_file`, `private_key` | required    | A private key of the App                                |
| `repositories`                    | see below   | The repositories to serve, such as `octo/alpha`         |
| `discover`                        | see below   | The account whose repositories to serve, such as `octo` |
| `discover_public`                 | `false`     | Let `discover` serve public repositories too            |
| `discover_interval`               | `90s`       | How often `discover` asks for the list, at least `10s`  |
| `organization`                    | see below   | The organization to serve, such as `octo`               |
| `runner_group`                    | the default | The runner group of the organization to use             |

One of these three is required:

- `organization` serves a whole organization, and is the best choice for one. It
  needs the same small number of connections for any number of repositories.
  GitHub decides which repositories can use the runners, by their
  [runner group](setup.md#runner-group-of-an-organization).
- `repositories` serves the repositories in the list. It is the best choice for
  a personal account.
- `discover` serves all repositories of an account that the App is installed on,
  except for public, archived and disabled ones. It is not well suited for many
  repositories. Each one needs its own connections for each runner set, even if
  it never has a job, and it takes longer until all of them are served.
  [Growth and limits of GitHub](design.md#growth-and-limits-of-github) has the
  numbers.

These rules apply:

- `organization` cannot be there together with `repositories` or a setting of
  `discover`, and `runner_group` needs `organization`.
- With `discover`, `repositories` is optional. It then only makes a difference
  for public repositories of the same account, which are served if they are in
  that list. Everyone can propose a change to a public repository, and its
  workflow may then run on your machines. `discover_public` allows that for all
  of them.
- `discover_public: true` and `discover_interval` are errors without `discover`,
  because they would have no effect.
- Without `runner_group`, onejob uses the default group. A group with another
  name must exist. It applies to all runner sets of the jobs provider. For
  another group, add another jobs provider.
- Upper and lower case do not matter in the names of accounts and repositories.
- A [private App](setup.md#github-app) can only be installed on the account that
  owns it. For another account, add another jobs provider with its own App.

You can add and remove repositories at any time. Read
[Change what is served at GitHub](operations.md#change-what-is-served-at-github)
before you change one of the other settings that say what is served.

### `jobs.NAME.runner_sets.NAME`

The name is what workflows use in `runs-on`. It must not be empty or have white
space or control characters, and two names in a jobs provider must not only
differ in upper and lower case.

| Setting   | Default                                      | Meaning                                                   |
| --------- | -------------------------------------------- | --------------------------------------------------------- |
| `image`   | `ghcr.io/jimeh/onejob-actions-runner:latest` | The [container image](#image-of-the-runner) of the runner |
| `min`     | `0`                                          | How many idle machines to keep ready                      |
| `max`     | no limit of its own                          | How many machines of the runner set may exist             |
| `targets` | required                                     | Where to create its machines, the best one first          |

Each target has the name of a compute config in `compute`, and one of its
variants in `variant`. The order matters: onejob uses the first target that has
room and works, and goes on to the next one otherwise. See
[Choosing a target](design.md#choosing-a-target).

Without a `max`, only the compute configs limit the runner set. A `max` of 0 is
an error. `min` cannot be higher than the machines that the limits allow. While
one of the compute configs of the runner set has a `max` of 0, only the `max` of
the runner set limits `min`, so you can pause one without a change of `min`.

A runner set with a `max` gets no machine until onejob has listed the machines
of each of its compute configs once, because some of them may belong to the set.
This also applies if you add a target while onejob runs. If the token of that
compute config is wrong, the whole runner set waits. Correct the token, or
remove the target again. A `max` of 0 for the compute config does not help if it
was never listed since onejob started, because its machines are unknown. If you
remove the target then, the runner set can exceed its `max` until the jobs that
still run there have ended.

#### Image of the runner

Every new machine pulls the image, and the jobs run in it. The default comes
from
[jimeh/onejob-actions-runner](https://github.com/jimeh/onejob-actions-runner),
for amd64 and arm64. It has these tags:

| Tag                                 | What it is                                         |
| ----------------------------------- | -------------------------------------------------- |
| `latest`                            | The newest image. It moves with every update       |
| `<runner version>`                  | The newest image with that runner. It moves too    |
| `<runner version>-<YYYYMMDD>.<run>` | One image. It never moves, so it is the one to pin |

If you pin an image, you have to update the setting by hand. GitHub gives no
jobs to a runner that was not updated
[within 63 days of a new version](https://docs.github.com/en/actions/reference/runners/self-hosted-runners).

onejob therefore warns in the log and in `onejob status` if the image that a new
machine pulled was made more than 30 days ago. The machine is used anyway.
[The image of a runner set is old](operations.md#the-image-of-a-runner-set-is-old)
says what to do. There is no warning if the image does not say when it was made.

The default image is based on Ubuntu 26.04. Programs that a job compiles need
the glibc of that version, and may not run on older systems. If that is a
problem, compile them in a container job with an older system, or use another
image.

The image has the client tools of Docker. They use the Docker of the machine,
and not one in the image.

[Setup of a machine](design.md#setup-of-a-machine) says what another image
needs.

#### Docker in jobs

Docker commands, Buildx, Compose, `docker://` steps, `services:` and
`container:` jobs work without extra setup, with the same syntax as on the
runners of GitHub. With another `image`, commands in steps need the client tools
in that image.

- Containers of a job run next to the runner, through the Docker of the machine.
  Bind mounts of the workspace, `/tmp` and the tool cache work. Any other path
  in `-v` is one of the machine, and not of the container of the runner. Named
  volumes and `services:` are not affected.
- Every job starts with an empty cache of images, apart from that of the runner,
  so it pulls its images each time. For builds, a cache in a registry or the
  `type=gha` cache of Buildx helps. A
  [disk template](disk-templates.md#images-for-jobs) can contain images that
  jobs use often.
- A job has root on its machine, because it can use Docker there. The machine is
  deleted afterwards.

[Runner in a container](design.md#runner-in-a-container) has the reasons.
