# Operations

This page is for those who look after a running onejob: how to see what it does,
change its config, update and stop it, and solve problems. It assumes the paths
and the systemd service from [Setup](setup.md). Run the commands in the
directory of onejob. [Design](design.md) explains why onejob behaves this way.

## See what onejob does

```sh
bin/onejob status --config ~/.config/onejob/onejob.yaml
```

This shows the compute configs, runner sets and machines, and then the problems
that onejob knows, such as why jobs wait. Here, both machines that the config
allows are in use:

```text
onejob is running since 3h12m

COMPUTE  MACHINES  STATE
london   2 of 2    ok

RUNNER SET   WAITING  RUNNING  IDLE  QUEUES
linux        1        2        0     2 of 2 connected
linux-large  0        0        0     2 of 2 connected

MACHINE                                RUNNER SET  QUEUE       STATE    AGE
onejob-mceykteu-bumhrtjg-q5c6jxe4sm3u  linux       octo/alpha  running  6m
onejob-mceykteu-bumhrtjg-k4w2mzq7hd5x  linux       octo/beta   running  2m

PROBLEMS
  jobs of linux wait: compute config "london" is full
```

- **Waiting** is the number of jobs that have no machine yet, also if one boots
  for them. It can be too low, because GitHub does not show all waiting jobs
  while the machines are busy. `unknown` means that onejob does not know the
  number of any queue: GitHub has not told it since the start or has not
  answered for more than 5 minutes, or no repository is served. With a plus
  sign, such as `1+`, the number of some queues is not known, and the others
  have that many.
- **Running** is the number of machines that have a runner, and **idle** the
  number of those that are ready for one.
- A **queue** is one repository or one organization in one runner set. It is
  connected if onejob gets its jobs from GitHub.

A machine has one of these states:

| State       | Meaning                                                                                                                                                          |
| ----------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `creating`  | onejob has requested it                                                                                                                                          |
| `unclear`   | Its creation failed, and it is not certain whether it exists                                                                                                     |
| `booting`   | It boots and runs its setup                                                                                                                                      |
| `checking`  | onejob found it after a restart, and does not know yet what it does                                                                                              |
| `idle`      | It is ready, and no queue has it                                                                                                                                 |
| `starting`  | A queue has it, and its runner is being started                                                                                                                  |
| `running`   | It has a runner, which runs a job or waits for one                                                                                                               |
| `uncertain` | A queue has it, but its runner may not take a job anymore. onejob asks GitHub until it is certain, but not if the machine belongs to no runner set of the config |
| `deleting`  | It is being deleted                                                                                                                                              |

Some rules for the command:

- Run it as the same user and with the same path of the config as `onejob run`.
  For another user, put `sudo -u USER` in front of it and write the path without
  `~`. It does not read the config, so it also works after a mistake in there.
- It finds the process by a socket in `/tmp`. If the unit of systemd has
  `PrivateTmp=` or onejob runs in a container, run the command in there too.
- It exits with 0 if onejob answers, also if there are problems.

### Use the status in a program

`--json` shows the status as JSON, with more details. Each problem has a `code`,
which stays the same, and a `text`, which can change at any time.
[Design](design.md#how-onejob-status-finds-the-process) says what else a program
can rely on.

| Code                         | Problem                                                            |
| ---------------------------- | ------------------------------------------------------------------ |
| `reload_refused`             | The last new config was refused                                    |
| `compute_not_listed`         | The machines of a compute config cannot be listed                  |
| `compute_problem`            | Something else is wrong with a compute config, such as a setting   |
| `compute_removed`            | A compute config was removed, but still has machines               |
| `jobs_unreachable`           | A jobs provider gets no answer                                     |
| `jobs_problem`               | A jobs provider has another problem, such as an old image          |
| `queues_failing`             | Queues cannot get jobs                                             |
| `jobs_waiting`               | Jobs of a runner set wait                                          |
| `machine_not_ready`          | A machine is still not ready                                       |
| `machine_not_checked`        | A machine cannot be checked                                        |
| `machine_not_deleted`        | A machine cannot be deleted                                        |
| `machine_unclear`            | It is not certain whether a machine exists                         |
| `machine_without_runner_set` | A machine has a runner, but belongs to no runner set of the config |
| `runner_not_removed`         | The runner of a machine cannot be removed                          |
| `health_address`             | The health check cannot listen on its address                      |

## Get an alert

Set [`health.address`](configuration.md#health), and let a program for
monitoring ask for `/readyz`. It fails if `/livez` does, or if a service that
onejob needs does not work for 5 minutes:

```sh
curl http://127.0.0.1:9180/readyz
```

`/livez` fails if the part of onejob that manages the machines has made no
progress for a minute, which means that it hangs:

```sh
curl http://127.0.0.1:9180/livez
```

It is for a supervisor that can ask such an address and then restarts onejob.
Docker and Kubernetes can, and systemd cannot. Never let a supervisor restart
onejob because of `/readyz`, because that does not repair a service.
[Health check](design.md#health-check) has the exact rules, such as why an
outage of GitHub can show later after a start.

A full compute config, a config that was refused and a machine that cannot be
deleted do not make either of them fail. They show in `onejob status`.

## Apply a change

After a change of the config or of a file with a secret, check the config and
tell onejob to read it again:

```sh
bin/onejob check --config ~/.config/onejob/onejob.yaml && sudo systemctl reload onejob
```

Without systemd, use `pkill -HUP -x onejob` in place of the second command.

Only what changed is applied, and jobs run on. The log then says
`the new config is in use` with the settings that changed. If it says
`the new config is not used, and the old one stays in use`, it also has the
reason, and so does `onejob status`. Nothing has changed then. If the config is
the same as the one in use, the log says
`the config was read again, and nothing changed`.
[Design](design.md#reading-the-config-again) has the details.

**Correct a refused config before onejob starts again.** With most mistakes, it
does not start. But the following changes are only refused while onejob runs. At
a start it accepts them, and then does not find some or all of the machines from
before. Those stay and cost money until you delete them:

| Change                                         | Machines that onejob does not find                                                                                                                   |
| ---------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------- |
| Another SSH key                                | All that are not in a `group` from the config. It cannot reach those in the group either                                                             |
| Another `organization`                         | All of the compute config                                                                                                                            |
| Another `group` of the compute config, or none | Those without the tag of this SSH key. They are from before the SSH key changed, or from a [version before 0.1.0](#update-from-a-version-before-010) |

To change the `organization` or the `group` of a compute config without that,
add another one with the new setting, and
[remove the old one](#remove-a-compute-config).

These changes are accepted while onejob runs, but need some care:

- If you change the `image` of a runner set, `allowed_sources`, `port` or what
  new machines of a variant are like, machines that no queue got yet are
  replaced. Those with a job, or with a runner that waits for one, stay as they
  are.
- Machines keep the `allowed_sources` with which they were created. onejob can
  only reach them from an address that the old and the new setting have.
- A lower `max_lifetime` also applies to machines that exist, so it can end jobs
  that run.
- Renaming a compute config, a jobs provider or a runner set is the same as
  removing it and adding another one. What was removed is
  [finished while onejob runs](design.md#what-is-not-configured-anymore), but
  not after a restart.
- A change of what is served at GitHub and the removal of a compute config have
  their own sections below.

### Change what is served at GitHub

You can add and remove repositories at any time.

Other changes give the queues new names, by which onejob finds the queue of a
machine: another organization, runner group or account for `discover`, or
another one of the settings `repositories`, `discover` and `organization`. While
onejob runs, it knows the old names too. After a restart it does not, and cannot
ask GitHub about the runners from before. Their machines would stay until they
power off or reach `max_lifetime`. So:

- [Apply such a change](#apply-a-change) while onejob runs. Do not restart it
  before the jobs from before have ended and their machines are gone.
- If you have to stop onejob for the change, let all jobs end first. Then wait a
  few minutes until onejob has deleted their machines. Idle machines that `min`
  asks for do not matter.

If you change between `repositories` and `discover`, rename a jobs provider or
move a repository to another one, GitHub counts the jobs that run for the new
names too. onejob then creates one machine too many for each of them, until they
end.

The scale sets from before stay at GitHub, because onejob never deletes them.
GitHub does not document which one gets a job if a repository and its
organization both have a scale set with the same name. A job that goes to the
old one waits for a runner that does not come. So delete the old scale sets, or
give the runner sets new names and use those in `runs-on`.

### Pause a compute config

Set its `max` to 0 and [apply that](#apply-a-change), for example if its service
has a problem. onejob creates nothing there, lets jobs finish and deletes all
other machines. Jobs use the next target of their runner set, or wait until you
raise `max` if there is none.

A runner set with its own `max` may not go on to the next target:

- The machines that are left on the paused compute config still count towards
  that `max`.
- If the compute config was never listed since onejob started, such as after a
  restart while its service is down, the runner set gets no machine at all.
  [Configuration](configuration.md#jobsnamerunner_setsname) says what you can do
  then.

### Remove a compute config

Always empty a compute config before you remove it. If you remove it at once,
onejob deletes its machines as long as it runs. But after a restart or a crash,
nothing deletes them, and they stay and cost money.

1. Set its `max` to 0, and [apply that](#apply-a-change).
2. Wait until the log or `onejob status` says that it can be removed. This takes
   until the last job has ended, and at least as long as `ready_timeout`, which
   is 10 minutes by default.
3. If onejob was killed while it created a machine, look for that machine at
   Krystal, because it can appear late.
4. Remove the compute config together with all targets on it, and apply that.
5. Keep its token valid until the log says
   `the compute config that was removed has no machine left`. That only takes a
   few seconds.
6. If onejob created its [groups at Krystal](setup.md#groups-at-krystal), you
   can delete them now.

For step 4, the config must be valid without the compute config:

- A runner set that has no other target goes too, and so does a jobs provider
  without a runner set. Write `jobs: {}` if none is left, or `jobs = {}` in
  TOML.
- Each `min` must fit the limits that are left.
- At least one compute config must stay. Leave the last one at a `max` of 0, or
  stop onejob.

## Stop onejob

`sudo systemctl stop onejob` stops it, and so does SIGTERM or Ctrl-C. Jobs that
run go on, and the next start takes their machines over. Machines that exist
cost money while onejob is stopped, because nothing deletes them.

onejob first waits for its calls in progress, and `onejob status` still works
then. Creating a machine can take 2 and a half minutes, so a supervisor must
wait for at least 3 minutes before it ends the process by force. The unit in
[Setup](setup.md#keep-it-running) has `TimeoutStopSec=3min` for that, and in
Docker Compose it is `stop_grace_period: 3m`. Otherwise a machine may stay
behind that onejob does not know yet.

`onejob run` ends with one of these:

| Exit code | Meaning                                                                                                                     |
| --------- | --------------------------------------------------------------------------------------------------------------------------- |
| 0         | onejob was told to stop                                                                                                     |
| 1         | It failed, or the config is wrong. A supervisor should start it again, because one reason is a part that ended unexpectedly |
| 2         | The arguments are wrong                                                                                                     |

## Update onejob

1. Read the [changes](https://github.com/jimeh/onejob/releases) of the new
   version, because settings can still change. If you built onejob before its
   first release, also read
   [Update from a version before 0.1.0](#update-from-a-version-before-010) now.
   The new version refuses some old settings.
2. [Install it](setup.md#install-onejob) over the old one. Run the commands for
   a release in the directory above the one of onejob, as the first time. For a
   build from source, run `git pull`, `mise run setup` and `mise run build` in
   the directory of onejob.
3. Check the config with the new version:

   ```sh
   bin/onejob check --config ~/.config/onejob/onejob.yaml
   ```

4. Restart onejob. Jobs run on, and idle machines are replaced:

   ```sh
   sudo systemctl restart onejob
   ```

`onejob status` may not work between the second and the last step, because the
command and the daemon are not the same version then.

### Update from a version before 0.1.0

This is only for those who built onejob from source before its first release.

**GitHub.** There was a setting `installation_id`, and `discover` was `true` or
`false`. Remove `installation_id` and `discover: false`, and put the name of the
account in place of `true`. Do that before you check the config with the new
version, which refuses the old settings. These changes keep the names of the
queues, so onejob still knows its machines.

**systemd.** If your unit has no line with `ExecReload`, add the one from
[Setup](setup.md#keep-it-running), run `sudo systemctl daemon-reload`, and
restart onejob once.

**Krystal.** The first versions always needed a `group`. With one, the settings
for Krystal and the token still work, and nothing changes there. To let onejob
create the groups instead:

1. Run the new version with `group` until the machines that the older version
   made are gone. That takes at most as long as `max_lifetime`, which is 12
   hours by default. Without `group`, onejob does not recognize them.
2. Give the token the
   [scopes for a config without a group](setup.md#krystal-cloud), remove
   `group`, and restart onejob. It does not accept this change while it runs.
3. Delete the old groups once the virtual machine group is empty.

To go back to a version that requires `group`, set it to the ID of the group
that onejob created. The log has it after the start, as `virtual_machine_group`.
First wait until no other group has machines of onejob. The older version does
not recognize those and never deletes them, so they would cost money until you
do. Every older version also needs the settings for GitHub that it knows.

## Problems

Start with `onejob status`. It names most problems, and the log has the history:

```sh
journalctl -u onejob --since "1 hour ago" --grep "WARN|ERROR"
```

### Jobs wait

The status says `jobs of NAME wait`, with the reason:

| Reason                                                  | What to do                                                                                                                              |
| ------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------- |
| `compute config "NAME" is full`                         | Wait for other jobs, or raise its `max`                                                                                                 |
| `the runner set has as many machines as its max allows` | Wait for other jobs, or raise the `max` of the runner set                                                                               |
| `compute config "NAME" is paused`, or all of them are   | Raise its `max` from 0                                                                                                                  |
| `compute config "NAME" was not listed yet`              | Wait for a minute after a start. If it lasts, the reason is behind it, such as a wrong token                                            |
| `compute config "NAME" cannot be listed`                | Look at the error and at the service                                                                                                    |
| `a machine that was found was not checked yet`          | Wait for a minute after a start                                                                                                         |
| `target NAME/VARIANT failed`                            | Look at the error behind it. onejob [tries it again](design.md#choosing-a-target) by itself, and at once after a change of its settings |
| `no runner could be prepared`                           | Look at the error from GitHub behind it                                                                                                 |

If nothing says so and the job still waits, compare `runs-on` in the workflow
with the names of the runner sets, and look whether the repository is served. In
an organization, the [runner group](setup.md#runner-group-of-an-organization)
decides that. A job waits about 3 minutes for a new machine in any case.

### GitHub refuses onejob

The log says `cannot get jobs from GitHub`, or
`cannot get the repositories from GitHub` if you use `discover`. With a wrong
`client_id` or key, the error says `check the client ID and the private key`.
Check

- `client_id` and the private key in the config,
- that the App is [installed](setup.md#key-and-installation) on the repository
  or account,
- its [permissions](setup.md#github-app), and
- the name of the repository, account or organization in the config.

It can take up to 15 minutes until onejob tries again. To try at once after you
changed something at GitHub, restart onejob.

### GitHub still has a session

The log and the status say `cannot open a session: HTTP 409`. GitHub only allows
one session for each queue, and another one is open:

- After onejob was killed, it is the one of the process before. It ends after
  about a minute, and onejob tries again every 10 seconds. There is nothing to
  do.
- If it takes longer, another onejob serves the same queue, such as one on
  another computer. Stop one of them, or give their runner sets different names.

### A setting for Krystal is wrong

The log says `a setting is wrong, and no machine can be created with it`, with
the name of the setting and its value. Correct it and
[apply the change](#apply-a-change).

Without the two optional [scopes](setup.md#krystal-cloud), a wrong package or
disk template only shows when onejob creates a machine, which with a `min` of 0
is when the first job waits. The log then says `cannot create machine` with a
reason.

### A machine is never ready

The log says `machine is still not ready` after a bit more than half of
`ready_timeout`, or `machine was never ready` after all of it. By default, that
is 5 and 10 minutes. If the reason is that onejob cannot connect, check that

- `allowed_sources` has the public IPv4 address of onejob as the machines see
  it,
- your security group allows port 22, or `ssh.port` if you set it, from the same
  address or from the machine of onejob, if you set `group`, and
- `ssh.port` in the config is the port on which the machines listen for SSH. The
  default is right unless your disk template changes it.

Machines only learn `allowed_sources` when they are created. If the address of
onejob changed, the machines from before stay unreachable. They are deleted once
their job has ended, or when they reach `max_lifetime`, which is 12 hours by
default.

If the log says that the setup script failed, it has the last lines of its
output. The status only says `its machine was never ready: stopped`, so look for
`cannot check machine` in the log.

If that output is `this disk was used by another machine of onejob`, the
`disk_template` was probably made from a machine that onejob had created. Such a
machine may have run a job, so onejob refuses its disk.
[Make the template from a new machine](disk-templates.md#make-a-template), and
use the template from before until then. If this happens once and with a
template that works otherwise, the first boot of the machine was interrupted,
and there is nothing to do.

### The image of a runner set is old

The status says `image "NAME" was 72d old when a new machine pulled it`, and the
log says `the image of a runner set is old`. Jobs still run, but GitHub gives no
jobs to a runner that was not updated within 63 days of a new version. Jobs
would then wait while onejob creates and deletes one machine after another. The
warning comes after 30 days.

- If the config has a fixed tag or a digest in
  [`image`](configuration.md#image-of-the-runner), put a newer one there and
  [apply that](#apply-a-change).
- If the tag is one that moves, such as `latest`, its updates have stopped. Look
  at the project that makes the image, or use another image.
- If you make the image yourself, build it again with the current version of the
  runner.

The warning in the status goes away at once when `image` changes. If the tag got
an update, it goes away with the next new machine, because only a new machine
pulls the image. Until then, the status says how long ago that last happened.
The log repeats the warning at most once a day for each runner set, unless
`image` changes or onejob restarts.

### A runner cannot be removed

The log says `cannot remove runner`. After half of `ready_timeout`, which is 5
minutes by default, the status says
`the runner of machine NAME cannot be removed`. onejob asks GitHub about a
runner if its queue has more machines than jobs, or if it is not clear whether
the runner works. Without an answer, it keeps the machine, because a job may run
there. Such a job goes on, and onejob deletes the machine once it has powered
off, or when it reaches `max_lifetime`.

The reason is behind it:

- `this queue is not configured` means that the machine is from before a restart
  and that its repository is not in the config anymore, or that
  [its queue has another name](#change-what-is-served-at-github) now. There is
  nothing to do. Every machine powers off after its job, but one without a job
  stays until `max_lifetime`, which is 12 hours by default.
- With any other reason, onejob asks again until it gets an answer. See
  [GitHub refuses onejob](#github-refuses-onejob) if GitHub refuses it.

### Machines are left at Krystal

`onejob status` lists all machines that onejob knows, and onejob tries to delete
a machine until that succeeds. First look whether the status says that the
compute config cannot be listed or was not listed yet. Machines can be missing
from the status then, until the service works again.

Otherwise, nothing deletes a machine at Krystal that has a name like
`onejob-mceykteu-bumhrtjg-q5c6jxe4sm3u` and stays missing from the status. The
cause can be

- a compute config that was removed before it was empty. Put it back, and
  [remove it](#remove-a-compute-config) the safe way.
- another SSH key or another installation of onejob. If the config has no
  `group`, the status then says
  `there are machines that onejob does not delete`. See
  [Lost SSH key](#lost-ssh-key).

Before you delete such a machine at Krystal, make sure that it does not belong
to another installation and has no job. Also wait until Krystal has finished
building it. If you delete it before, its disk and an IP address stay, which may
cost money and do not show whose they were. Delete it from the trash too.

### Another process runs

`another onejob process runs with the same SSH key` means what it says. Only one
process can run for each SSH key, because each would delete the machines of the
other. onejob can only notice that on the same computer and with the same key
file. It does not notice a process that uses a copy of the directory. Before you
move onejob to another computer or directory, stop the first process.

### Lost SSH key

Restore the file from your copy. If there is none:

1. Stop onejob.
2. Wait until all jobs have ended and Krystal has finished building each
   machine. Then delete the machines in the virtual machine group at Krystal,
   also from the trash. Deleting one that is still being built leaves its disk
   and an IP address behind.
3. Create a [new key](setup.md#ssh-key), and start onejob. Without a `group` in
   the config, it creates new groups, and you can delete the old ones then.

If you skip the second step and the config has no `group`, nothing deletes the
old machines, and they cost money until you do. onejob only logs a warning with
their names. To let onejob delete them, set `group` to the ID of their virtual
machine group, and restart onejob. Keep the name of the compute config. Once
they are gone, remove `group` and restart onejob again. It does not accept
either change while it runs.

If the config has a `group`, onejob still deletes the old machines in it. It
cannot reach them, but it deletes those whose job has ended, because they power
off. The others count towards `max` until they reach `max_lifetime`, which is 12
hours by default.
