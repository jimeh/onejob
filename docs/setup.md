# Setup

This page goes from nothing to a running daemon, for a personal GitHub account
or an organization, and with virtual machines at Krystal Cloud. After that,
[Operations](operations.md) describes how to look after it, and
[Configuration](configuration.md) describes every setting.

You need:

- A computer that is always on and runs Linux or macOS, such as a small virtual
  machine. It needs a fixed public IPv4 address, because the machines only let
  that address in. It makes HTTPS connections to GitHub and Krystal, and SSH
  connections to the machines that it creates. Nothing has to reach it from
  outside.
- A personal GitHub account, or an organization that you own.
- An account at Krystal Cloud, with an organization that has nothing else in it.

These are the steps:

1. [Install onejob](#install-onejob).
2. [Create a GitHub App](#github-app).
3. [Create a token for Krystal and look up the IDs](#krystal-cloud).
4. [Create an SSH key](#ssh-key).
5. [Write the config](#config).
6. [Run it](#run-it), and [keep it running](#keep-it-running).

Run all commands on this page on that computer, and those with `bin/onejob` in
the directory of onejob, which the first step creates.

## Install onejob

Install a release, or build onejob from source. Both create the program
`bin/onejob`, and `bin/onejob version` shows its version.

### From a release

Each [release](https://github.com/jimeh/onejob/releases) has programs for Linux
and macOS. Set the version to that of the release, without the `v`, and the
system to `linux_amd64`, `linux_arm64`, `darwin_amd64` or `darwin_arm64`, where
`darwin` is macOS:

```sh
version=X.Y.Z
system=linux_amd64
```

Then download the program, check it and unpack it into the directory `onejob`:

```sh
url=https://github.com/jimeh/onejob/releases/download/v$version
curl -fLO "$url/onejob_${version}_$system.tar.gz"
curl -fLO "$url/checksums.txt"
sha256sum --check --ignore-missing checksums.txt
mkdir -p onejob
tar -xzf "onejob_${version}_$system.tar.gz" -C onejob --strip-components=1
cd onejob
```

On macOS, use `shasum -a 256` in place of `sha256sum`. The programs are not
signed by Apple, so macOS refuses to start one that a browser downloaded.

With the [command line program of GitHub](https://cli.github.com), you can also
check that the release workflow of this repository built the file:

```sh
gh attestation verify "../onejob_${version}_$system.tar.gz" --repo jimeh/onejob \
  --signer-workflow jimeh/onejob/.github/workflows/release.yml \
  --source-ref refs/heads/main
```

### From source

First
[install mise and activate it in your shell](https://mise.jdx.dev/getting-started.html),
and open a new shell. Then run:

```sh
git clone https://github.com/jimeh/onejob
cd onejob
mise run setup
mise run build
```

### Make a directory for the config

The rest of this page puts the config and its secrets into one directory that
only the user of onejob can read. It is outside of the directory of onejob, so
that the secrets cannot end up in a commit:

```sh
mkdir -p -m 700 ~/.config/onejob
```

## GitHub App

onejob uses a GitHub App of your own to register runners. The App belongs to the
account whose repositories onejob shall serve:

1. Create the App for your [personal account](#app-for-a-personal-account) or
   for an [organization](#app-for-an-organization).
2. Get its [key and install it](#key-and-installation).

The App must stay private, so that it can only be installed on the account that
owns it. That is the choice **Only on this account**, which the addresses below
make for you. Everyone can install a public App. onejob only serves the accounts
in its config, but it knows them by their names. If your account gets another
name, someone else can take the old one, install the App and have their jobs run
on your machines.

### App for a personal account

This address opens the form with everything filled in. Replace `ACCOUNT` with
the name of your account, in both places:

```text
https://github.com/settings/apps/new?name=onejob-ACCOUNT&url=https://github.com/ACCOUNT&public=false&webhook_active=false&administration=write
```

Or do it by hand. Open **Settings**, **Developer settings**, **GitHub Apps** and
create an App:

- Any unique name will do, and the address of your GitHub profile works as the
  homepage.
- Turn the webhook off, because onejob does not need it.
- Under the repository permissions, give it read and write access to
  **Administration**. GitHub adds read access to the metadata. It needs nothing
  else.
- Allow the installation only on this account.

### App for an organization

You have to be an owner of the organization. This address opens the form with
everything filled in. Replace `ORGANIZATION` with the name of the organization,
in all three places:

```text
https://github.com/organizations/ORGANIZATION/settings/apps/new?name=onejob-ORGANIZATION&url=https://github.com/ORGANIZATION&public=false&webhook_active=false&organization_self_hosted_runners=write
```

Or do it by hand. Open the **Settings** of the organization, **Developer
settings**, **GitHub Apps** and create an App as described
[above](#app-for-a-personal-account), but with another permission: under the
organization permissions, give it read and write access to **Self-hosted
runners**. It needs no access to the administration of repositories.

### Key and installation

1. Note the **Client ID** on the page of the App. It is `client_id` in the
   config.
2. Generate a private key there. The browser downloads a PEM file, which belongs
   in `~/.config/onejob` as `github.pem`. If onejob runs on another computer
   than your browser, copy it from there and then delete the download:

   ```sh
   scp DOWNLOADED.pem USER@HOST:.config/onejob/github.pem
   ```

   On the computer of onejob, run `chmod 600 ~/.config/onejob/github.pem`.

3. Install the App on the account. For a personal account, select the
   repositories that onejob shall serve. For an organization, the
   [runner group](#runner-group-of-an-organization) decides that.

### Runner group of an organization

In an organization, onejob puts its runners into the default runner group. All
private repositories can use that one unless someone changed it. To let only
some repositories use the runners, open the **Settings** of the organization,
**Actions**, **Runner groups**, and change the access of the group there.

With the Team plan or a higher one, you can also create a group for onejob on
the same page. Its name is then `runner_group` in the config. onejob does not
create it.

### Public repositories

Prefer private repositories. Everyone can propose a change to a public one, and
the workflow in it may then run on your machines.

With a personal account, onejob only serves the public repositories that you
list, unless you turn on `discover_public`. In an organization, public
repositories cannot use the runners unless someone allowed them in the runner
group. If that is so, onejob logs a warning when it starts,
`public repositories can use the runner group`, and serves them. If it cannot
find out, it logs
`cannot find out whether public repositories can use the runner group`, and
works anyway.

## Krystal Cloud

Use an organization that has nothing else in it. A token for the API cannot be
limited to a group of machines, so it can delete everything in its organization.

onejob creates a virtual machine group and a security group there by itself. To
use your own, which needs other scopes, read [Your own groups](#your-own-groups)
first.

Create an **API token** with these scopes:

- `virtual_machines`
- `virtual_machine_groups`
- `security_groups`
- `trash_objects:read`
- `trash_objects:purge`
- `disks:read`
- `tasks:read`

These two are optional. With them, onejob checks the packages and disk templates
in the config when it starts, and when they change:

- `virtual_machine_packages:read`
- `disk_templates:read`

If a scope is missing, the log of onejob names it.

Put the token into the file `krystal_token`. Run this command, paste the token
and press Enter. The terminal does not show it:

```sh
read -rs token
```

Then write the file:

```sh
(umask 077 && printf '%s\n' "$token" > ~/.config/onejob/krystal_token)
unset token
```

### IDs and permalinks

The config needs the ID of the organization, and the permalinks of a data
center, its public network, a package and a disk template. A package is a size
of machine. A permalink is a readable name, such as `uk-lon-01`. The API lists
all of them. This works best with a second token that has the scopes
`organizations:read`, `virtual_machine_packages:read` and `disk_templates:read`,
and that you delete afterwards. Run this command, paste that token and press
Enter:

```sh
read -rs lookup_token
```

Then find the ID of the organization:

```sh
api=https://api.katapult.io/core/v1
krystal() {
  printf 'Authorization: Bearer %s\n' "$lookup_token" | curl -sS --globoff -H @- "$api/$1"
}
krystal organizations
```

Put it in place of `org_example` to list the rest:

```sh
organization=org_example
krystal data_centers
krystal "virtual_machine_packages?per_page=100"
krystal "organizations/organization/available_networks?organization[id]=$organization"
krystal "organizations/organization/disk_templates?organization[id]=$organization&include_universal=true&per_page=100"
```

Each answer is JSON on one long line. If `jq` is installed, add `| jq` to a
command to make it readable.

Once you have everything, remove the token from the shell:

```sh
unset lookup_token
```

The disk template must be Ubuntu 24.04. onejob is only tested with
`templates/ubuntu-24-04-cloud`. Once everything works, you can make
[one of your own](disk-templates.md) with which machines start faster. Never
make it from a machine that onejob created.

## SSH key

onejob reaches its machines with one SSH key, which you create once:

```sh
ssh-keygen -t ed25519 -N '' -f ~/.config/onejob/ssh_key
```

Keep a copy of this file in a safe place, and never replace it while there are
machines. With another key, onejob cannot reach them, and may never delete them.
[Lost SSH key](operations.md#lost-ssh-key) says what to do then.

## Config

Copy one of the examples into `~/.config/onejob`. This page uses the first one:

- [examples/onejob.yaml](examples/onejob.yaml)
- [examples/onejob.toml](examples/onejob.toml)

```sh
cp docs/examples/onejob.yaml ~/.config/onejob/
```

Then change these settings:

- `allowed_sources` is the public IPv4 address of onejob as the machines see it,
  followed by `/32`. On a machine at Krystal, `ip -4 -br addr` shows it. Behind
  a router that translates addresses, it is the public address of the router.
- `organization` and each `package` are what you found
  [above](#ids-and-permalinks). Also compare `data_center` and `network`.
- `client_id` is that of your GitHub App.
- `repositories` are those of your personal account that onejob shall serve. For
  an organization, replace the setting with `organization` and its name.
- `max` of the compute config is the highest number of machines that you want to
  pay for at the same time.
- If one size of machine is enough, remove the variant `large`, the target that
  uses it, and the runner set `linux-large`.

Then check the config:

```sh
bin/onejob check --config ~/.config/onejob/onejob.yaml
```

This finds mistakes in the config and in the keys. It sends no request, so it
does not find a wrong token, ID or name, or a placeholder of the example that
you forgot.

## Run it

```sh
bin/onejob run --config ~/.config/onejob/onejob.yaml
```

The log goes to stderr. After a few seconds, it should have no lines with `WARN`
or `ERROR`, and two messages show that everything works:

- `listening for jobs` comes from GitHub, for each repository and runner set, or
  once for each runner set of an organization.
- `the virtual machine group and the security group are ready` comes from
  Krystal, for each compute config without a `group`. With a `group`, there is
  no such line.

In another terminal, look at what onejob does:

```sh
bin/onejob status --config ~/.config/onejob/onejob.yaml
```

Each compute config should be `ok`, all queues should be connected, and there
should be no problems. With many repositories, it takes a while until all are
connected.

If something is wrong, [Problems](operations.md#problems) says what the messages
mean. onejob goes on after most errors, so correct the config and
[apply the change](operations.md#apply-a-change).

### Run a first job

The names of the runner sets are what workflows use in `runs-on`. To try it, put
this into the file `.github/workflows/onejob.yml` in one of the repositories:

```yaml
on: push
jobs:
  test:
    runs-on: linux
    steps:
      - run: echo "Hello from a machine of my own"
```

The first job waits about 3 minutes, because its machine has to boot and to
install Docker. With a `min` of 1 or more, onejob keeps idle machines ready,
which cost money all the time.

## Keep it running

onejob stays in the foreground. To start it with the computer and to keep its
log, let systemd run it. Stop the one in the terminal with Ctrl-C first. Jobs
that run go on, and the next process takes their machines over. Then run this in
the directory of onejob:

```sh
sudo tee /etc/systemd/system/onejob.service > /dev/null <<EOF
[Unit]
Description=onejob
Wants=network-online.target
After=network-online.target

[Service]
User=$USER
ExecStart=$PWD/bin/onejob run --config $HOME/.config/onejob/onejob.yaml
ExecReload=/bin/kill -HUP \$MAINPID
Restart=on-failure
RestartSec=10
TimeoutStopSec=3min

[Install]
WantedBy=multi-user.target
EOF
sudo systemctl daemon-reload
sudo systemctl enable --now onejob
```

These are the commands that you need from then on:

| Command                         | Purpose                                                      |
| ------------------------------- | ------------------------------------------------------------ |
| `journalctl -u onejob -f`       | Show the log                                                 |
| `sudo systemctl reload onejob`  | [Apply a change](operations.md#apply-a-change) of the config |
| `sudo systemctl restart onejob` | Start the new version after an update                        |

Without systemd, such as on macOS, another supervisor has to restart onejob if
it ends, and give it [time to stop](operations.md#stop-onejob). If you close the
terminal of a onejob that no supervisor runs, it goes on without a visible log,
and `pkill -TERM -x onejob` stops it. The terminal sends the signal SIGHUP when
it closes, so onejob also reads its config again.

## Groups at Krystal

There is nothing to do here for a new setup. Without the setting `group`, onejob
creates a virtual machine group and a security group for each compute config,
and repairs them if someone changes them. The security group only lets
`allowed_sources` in, over SSH. Both have the same name, which starts with
`onejob-`, and the log shows it after the start. [Groups](design.md#groups)
explains how this works.

- Do not rename them, because onejob would create new ones.
- Do not add rules to the security group, because onejob removes them.
- If several installations of onejob share an organization, give their compute
  configs different names.
- onejob never deletes the groups. After you have
  [removed a compute config](operations.md#remove-a-compute-config), you can
  delete both at Krystal, once the virtual machine group is empty. Deleting a
  security group opens its machines to the internet within seconds.

### Your own groups

To use rules of your own, or a token that cannot change security groups, create
the two groups yourself:

1. Create a virtual machine group for the compute config, and put nothing else
   into it. Neither another compute config nor another installation may use it.
2. Create a security group and associate it with the virtual machine group. It
   must allow all outgoing traffic, but not all incoming traffic. It needs one
   rule for incoming traffic, which allows TCP port 22, or `ssh.port` if you set
   it, from the public IPv4 address of onejob. If onejob runs on a machine at
   Krystal, the rule can name that machine instead of an address. onejob creates
   no machines if there is no security group, but it does not check the rules.
3. Set `group` in the config to the ID of the virtual machine group. This
   command finds it, as [above](#ids-and-permalinks) but with a token that has
   the scope `virtual_machine_groups:read`:

   ```sh
   krystal "organizations/organization/virtual_machine_groups?organization[id]=$organization"
   ```

The token then needs `security_groups:read` in place of `security_groups` and
`virtual_machine_groups`. With the optional scope `virtual_machine_groups:read`,
onejob can tell a wrong ID from a missing security group.
