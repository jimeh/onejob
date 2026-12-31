# Setup

This goes from nothing to a running daemon, with a personal GitHub account and
virtual machines at Krystal Cloud. [Configuration](configuration.md) describes
every setting, and [Design](design.md) explains how onejob works.

onejob runs on a computer that is always on, such as a small virtual machine. It
needs outgoing HTTPS connections to GitHub and Krystal, and SSH connections to
the machines that it creates. Nothing has to reach it from outside. It needs a
fixed public IPv4 address, because the machines only let that address in.

## Build onejob

There is no release yet. With [mise](https://mise.jdx.dev):

```sh
mise run setup
mise run build
```

This creates the program `bin/onejob`.

The rest of this page puts the config and its secrets into one directory that
only the user of onejob can read:

```sh
mkdir -m 700 onejob-config
```

## GitHub App

onejob uses a GitHub App of your own to register runners.

1. Open **Settings**, **Developer settings**, **GitHub Apps** and create an App.
   Turn the webhook off, because onejob does not need it. Allow the installation
   only on your own account.
2. Under the repository permissions, give it read and write access to
   **Administration**. GitHub adds read access to the metadata. It needs nothing
   else.
3. Note the **Client ID** on the page of the App. It is `client_id` in the
   config.
4. Generate a private key there. The browser downloads a PEM file. Move it into
   the directory as `github.pem`, and run `chmod 600` on it.
5. Install the App on your account, on the repositories that onejob shall serve.
   The address of the page that then opens ends with a number, such as
   `https://github.com/settings/installations/12345678`. That is
   `installation_id`.

Prefer private repositories. Everyone can propose a change to a public one, and
the workflow in it may then run on your machines.

## Krystal Cloud

Use an organization that has nothing else in it. A token for the API cannot be
limited to a group of machines, so it can delete everything in its organization.

onejob does not create the two groups below yet, so for now you create them
yourself:

1. Create a **virtual machine group** for each compute config, and put nothing
   else into it. onejob deletes the machines that it created there.
2. Create a **security group** and associate it with the virtual machine group.
   It needs one rule for incoming traffic, which allows TCP port 22 from the
   public IPv4 address of onejob, and it must allow all outgoing traffic. If
   onejob runs on a machine at Krystal, the rule can name that machine instead
   of an address. onejob creates no machines if there is no security group, but
   it does not check the rules.

Then create an **API token** with these scopes:

- `virtual_machines`
- `security_groups:read`
- `trash_objects:read`
- `trash_objects:purge`
- `disks:read`
- `tasks:read`

If one is missing, the log of onejob names it. Write the token to the file
`krystal_token` in the directory:

```sh
(umask 077 && cat > onejob-config/krystal_token) # Paste it, then press Ctrl-D.
```

### IDs and permalinks

The config needs the ID of the organization and of the virtual machine group,
and the permalinks of a data center, its public network, a package and a disk
template. A package is a size of machine. A permalink is a readable name, such
as `uk-lon-01`. The API lists all of them. This works best with a second token
that has the scopes `organizations:read`, `virtual_machine_groups:read`,
`virtual_machine_packages:read` and `disk_templates:read`, and that you delete
afterwards:

```sh
read -rs lookup_token # Paste it, then press Enter.
api=https://api.katapult.io/core/v1
organization=org_example
krystal() { curl -sS --globoff -H "Authorization: Bearer $lookup_token" "$api/$1"; }

krystal organizations
krystal data_centers
krystal virtual_machine_packages
krystal "organizations/organization/available_networks?organization[id]=$organization"
krystal "organizations/organization/disk_templates?organization[id]=$organization"
krystal "organizations/organization/virtual_machine_groups?organization[id]=$organization"
```

The disk template must be Ubuntu 24.04, because onejob is only tested with that.

## SSH key

onejob reaches its machines with one SSH key, which you create once:

```sh
ssh-keygen -t ed25519 -N '' -f onejob-config/ssh_key
```

Keep a copy of this file in a safe place, and never replace it while there are
machines. onejob also needs it to recognize them, so with another key it can
reach none of the machines that exist. See [Lost SSH key](#lost-ssh-key).

## Config

Copy one of the examples into the directory, and change what is different for
you:

- [examples/onejob.yaml](examples/onejob.yaml)
- [examples/onejob.toml](examples/onejob.toml)

`allowed_sources` is the public IPv4 address of onejob as the machines see it,
followed by `/32`. Then check the config:

```sh
bin/onejob check --config onejob-config/onejob.yaml
```

This finds mistakes in the config and in the keys. It sends no request, so it
does not find a wrong token or ID.

## Run it

```sh
bin/onejob run --config onejob-config/onejob.yaml
```

The log goes to stderr. After a few seconds, it should say `listening for jobs`
for each repository and runner set, and have no errors. The names of the runner
sets are what workflows use in `runs-on`:

```yaml
jobs:
  test:
    runs-on: linux
    steps:
      - run: echo "Hello from a machine of my own"
```

The first job waits about 3 minutes, because its machine has to boot and to
install Docker. With a `min` of 1 or more, onejob keeps idle machines ready,
which cost money all the time.

onejob reads its config and all secrets when it starts, for now. To apply a
change, stop it and start it again.

### Stopping

onejob stops after SIGTERM or SIGINT (Ctrl-C), and then exits with 0. Jobs that
run go on, and the next start takes their machines over. Machines that exist
cost money while onejob is stopped, because nothing deletes them.

It first waits for its calls in progress. Creating a machine can take 90
seconds, so let a supervisor wait for at least 2 minutes before it ends the
process by force, such as with `TimeoutStopSec=2min` in systemd or
`stop_grace_period: 2m` in Docker Compose. Otherwise a machine may stay behind
that onejob does not know yet.

If onejob exits with 1, it failed or the config is wrong. A supervisor should
start it again, because one reason is a part that ended unexpectedly. The exit
code for wrong arguments is 2.

## Problems

### A machine is never ready

The log says `machine is still not ready` after a bit more than 5 minutes, or
`machine was never ready` after 10 minutes. If the reason is that onejob cannot
connect, check that

- `allowed_sources` has the public IPv4 address of onejob as the machines see
  it,
- the security group allows port 22 from the same address, or from the machine
  of onejob, and
- `port` in the config is the port on which the machines listen for SSH. The
  default is right unless your disk template changes it.

Machines only learn `allowed_sources` when they are created. If the address of
onejob changed, the machines from before stay unreachable. They are deleted once
their job has ended, or after 12 hours.

If the log says that the setup script failed, it has the last lines of its
output.

### Another process runs

`another onejob process runs with the same SSH key` means what it says. Only one
process can run for each SSH key, because each would delete the machines of the
other. onejob can only notice that on the same computer. Before you move onejob
to another one, stop it on the first one.

### Lost SSH key

Restore the file from your copy. If there is none:

1. Stop onejob.
2. Wait until all jobs have ended, and delete the machines in the virtual
   machine group at Krystal, also from the trash.
3. Create a new key, and start onejob.

If you skip the second step, onejob cannot reach the old machines. Those whose
job has ended are still deleted, because they power off. The others count
towards `max` and cost money until they are 12 hours old.
