# Design

This describes the intended design. The pool, the provider interfaces and access
over SSH exist, but no jobs or compute provider does yet. The interfaces may
change once the first ones use them.

## Overview

```text
GitHub repo A ─┐                                               ┌─ VM
GitHub repo B ─┼─ jobs.Provider ─── pool ─── compute.Provider ─┼─ VM
GitHub repo C ─┘                                               └─ VM
```

- A **queue** is the smallest scope that a runner can be registered for. For a
  personal GitHub account that is one repository.
- A **jobs provider** reports how many jobs each queue has, and prepares runners
  that take exactly one job.
- A **compute provider** creates, lists and deletes machines.
- An **access provider** looks at a machine from the inside and starts a runner
  on it. The first one uses SSH.
- The **pool** decides how many machines exist and which queue gets one. It
  contains nothing specific to a CI system or compute service.

## Life of a machine

1. The pool creates a machine. Its cloud-init user data gives onejob access over
   SSH, and runs the **setup script** of the jobs provider. For GitHub, that
   script installs Docker and pulls the image of the runner.
2. The pool checks the machine until the setup succeeded. Then the machine is
   idle. The CI system does not know about it, so it can still serve any queue.
3. The pool gives the machine to a queue, and asks the jobs provider for a
   runner. In one step over SSH, the machine records the queue and then starts
   the script of the runner.
4. The runner takes one job. It runs detached from the SSH connection, so that
   onejob can restart without interrupting the job.
5. The machine powers off when the runner exits, and the pool deletes it.

## Pool size

- `min` is the number of idle machines to keep waiting. The default is 0.
- `max` is the number of machines that may exist in total, and so the number of
  jobs that can run at the same time.

```text
target = min(max, demand of all queues + min idle)
```

Idle machines count towards `max`, but are used first, so they do not reduce the
number of concurrent jobs. At full load there are fewer than `min` idle
machines. Machines that are not needed are deleted, those that still boot first.

A machine **covers** one job of the queue that it was given to. A queue with
more jobs than machines waits in line:

- The queue that has waited longest gets the next machine.
- It then goes to the end of the line if it still waits. A queue with many jobs
  does not take two machines in a row while others wait.
- If the jobs provider cannot prepare a runner for a queue, the next queue gets
  the machine. The failed queue is tried again after 10 seconds.

If a machine could not be created, it is not known whether it exists. It keeps
its place in `max` until 2 minutes passed without a sign of it. If it is found,
it is deleted. A machine that stops before it was ever ready failed to build or
to run its setup script, and is deleted too. Both keep their place for 2 minutes
after the deletion. This limits how often a creation or a build that always
fails is repeated. If the machine cannot be deleted, another one is created
after 10 minutes if `max` allows it. A machine that ran a job is replaced at
once.

The pool also tells the jobs provider the **capacity** of each queue: how many
jobs it may have, given the machines that other queues hold. Machines that are
being deleted count as free, because a deletion usually ends before the next
poll does. If it keeps failing, the capacity is too high until it succeeds.

## Retiring a runner

A job can be canceled after its queue got a machine. The runner then waits for a
job that does not come, and holds a machine that another queue may need.

When a queue has more machines than jobs for one minute, the pool asks the jobs
provider to remove as many runners as there are too many. The delay avoids
asking each time a job ends, because the demand falls before the machine powers
off.

The runner may take a job at the same moment, so the CI system has the last
word:

- The runner is removed: the pool deletes the machine.
- The runner has a job: the machine is left alone. The pool asks again later if
  there are still too many. A provider gives this answer only if it is sure.
- The call fails, or the provider is not sure: the runner may be removed or not.
  The pool asks again until it gets an answer, even if the queue has enough jobs
  again. Until then the machine is neither deleted nor counted as spare.

The same question settles a start that failed, because the runner may run
anyway.

The pool also asks it once for every runner that it finds after a restart, even
if it does not know the demand of the queue yet. The machine only records its
queue. It does not know whether the previous process removed its runner, or
whether the runner ever started. Relying on such a runner could leave a job
waiting until the machine reaches the maximum lifetime. A runner that has a job
keeps it. The cost is that a runner that still waited for its job is removed, so
the job may have to wait for a new machine.

How a provider can answer depends on the CI system:

- GitHub refuses to remove a runner that has a job.
- GitLab can pause a runner, which stops it from getting jobs. After that, the
  provider checks whether it has one. Checking first would leave a gap in which
  it can take a job. If the provider cannot rule out a request for a job that
  was sent before the pause, it returns an error.

## Rules

- **Never more than `max` machines.** Only the pool creates and deletes
  machines, and it makes those decisions one at a time. Machines count until
  they are deleted, including those that are still being built. After a restart
  with a lower `max` there can be more. Jobs that run already are left to
  finish, and nothing is created until there is room. There is one other
  exception. If onejob is killed while it creates a machine, that machine may
  appear only after the next process has looked. Then there can be one too many
  for a short time for each such call. It is deleted once it was checked.
  Preventing this needs a database or a pause at every start.
- **Never start more than `max` jobs.** This follows from the limit on machines,
  because the pool only uses machines that it created below `max`. It also gives
  no machine to a queue while `max` others have a runner or may have one,
  without those that are being deleted. This matters if the compute provider
  does not list a machine for a while.
- **Never reuse a machine.** One that was given to a queue is only ever deleted,
  even if its runner did not start.
- **Never use a machine of an earlier process.** The pool gives a machine to a
  queue only if the running process created it. A job with root access can
  change or remove the record of the queue on its machine. Without this rule,
  that machine could get the runner credential of another repository. A machine
  that the pool finds without a queue is therefore deleted once it is ready. A
  job that removes the record only loses its own machine. One that records
  another queue gains nothing: that queue has no runner of this name, so the
  machine is deleted. The cost is that idle and booting machines are replaced
  after a restart. It is small, because `min` is 0 by default.
- **Never leak a machine.** At startup and every 10 seconds, the pool lists the
  machines of the compute provider. It deletes those that are stopped, and those
  older than the maximum lifetime of 12 hours. A failed deletion is repeated
  until it succeeds.
- **Never delete a machine that may have a job.** The pool deletes a machine
  that was given to a queue only if it is stopped, if its runner was removed, or
  if it reached the maximum lifetime. The lifetime is a hard limit and the only
  case in which a job is interrupted, unless the job changed the record of its
  queue.
- **Never start a job on an old machine.** An idle machine is replaced when it
  is 4 hours old. Preparing a runner can take a while, so the pool checks the
  age again right before it starts the runner, and also that the machine has not
  stopped. A job that starts at once then has at least 8 hours. A job that a
  waiting runner picks up later has less.
- **Never wait for a broken machine.** A new machine that is not ready after 10
  minutes is replaced. The pool logs a warning, because the cause may be a
  firewall or a wrong port, and nothing else shows that. This does not apply to
  machines of an earlier process, because they may have a runner. One that never
  becomes ready keeps its place until the maximum lifetime, unless someone
  deletes it at the compute service.
- **Never interrupt a job by restarting.** Before a machine starts a runner, it
  records locally which queue it was given to. After a restart, the pool checks
  this over SSH. A machine with a queue covers one job of that queue, and is
  left to finish if its runner has a job. One without is deleted. Until the
  check succeeds, the machine is left alone and counts towards `max`, because it
  may have a runner. No machine is created or given to a queue until every
  running machine that was found has been checked once, because the job of the
  queue may already run on one of them. A check that hangs is given up after 1
  minute and does not hold this up again. When onejob stops, it first waits for
  the calls in progress, so that no start is cut in half.
- **Never trust an old answer.** A list of machines can be older than a creation
  or deletion that ended meanwhile. A machine that is missing from it is only
  forgotten if the list began at least 2 minutes after the machine was created.
  While a runner is being started, its machine is never forgotten.
- **Never delete what onejob did not create.** Compute providers only list
  machines of their own installation, such as those in a dedicated group.
- **Keep credentials off the machines.** They never get the API token of the
  compute service or the key of the GitHub App, only a runner credential that is
  valid for one job.

The times above are defaults of the pool.

The compute service is the source of truth for which machines exist, and each
machine for the queue that it was given to, so there is no database. The SSH key
must survive a restart. Only one onejob process may run per installation.

If a repository is removed while onejob is down, its runners are treated like
all others that are found. If the jobs provider no longer serves the queue or
cannot reach the repository, it returns an error. Then the machine stays until
it powers off or reaches the maximum lifetime.

## Access over SSH

A machine needs Linux with systemd, cloud-init, OpenSSH, Bash, coreutils and
util-linux. This is tested on Ubuntu 24.04. onejob logs in as root and sends a
small Bash program with every call, so nothing of onejob is installed that could
have another version after an upgrade. The machine keeps its state in
`/var/lib/onejob`. Only the format of those files must stay compatible.

**Identity.** onejob has one Ed25519 key, in a file that it creates if there is
none. The host key of each machine is derived from that key and the name of the
machine, and is part of its user data. onejob therefore knows which host key to
expect, also after a restart, and never trusts an unknown one. This matters
because addresses are reused, and a start sends a credential. A job can read the
user data of its own machine. It finds the host key of that machine and the
public key of onejob there, which do not help to reach or impersonate another
machine. Users of the API of the compute service can read them too, but they can
already delete or replace the machine. If the key file is lost, no existing
machine can be reached. Each one stays until it stops or reaches the maximum
lifetime.

**Setup.** The setup script runs once, as root, and the machine records its exit
status. The machine is not ready before that status is 0. If the script fails,
the check returns an error with the status, which the pool logs. The machine
powers off 30 seconds later, and the pool waits before it creates another one,
as for a failed build. It also powers off if the status cannot be recorded, such
as when the script filled the disk. The output of the script stays on the
machine, in `/var/lib/onejob/setup.log`.

**Claim.** A start that was sent before a restart can still be on its way.
Checking a machine that has no queue therefore also claims it for the new
process, so that the old start fails. Otherwise its job would be interrupted,
because the pool deletes the machine. Each process has a random token. The check
adds it to a list on the machine, and a start fails unless its token is the last
one. A check whose token is in the list but not the last one fails too, so an
old check that arrives late cannot take the machine back.

**Start.** Checks and starts hold the same lock on the machine, one at a time:

1. The script arrives over stdin, and goes to a file in memory that only root
   can read. A lost connection looks like the end of the script, so the length
   must match.
2. The start fails if a queue is recorded, the claim is not the last one, or the
   setup did not succeed.
3. systemd gets a unit that powers the machine off when it ends, for whatever
   reason. The unit first waits for the lock.
4. The queue is recorded, and the lock is released.
5. The unit runs the script if a queue is recorded, and fails otherwise.

Because the unit exists before the record, the machine powers off even if the
start is interrupted between the two.

**One boot.** A machine that boots a second time powers off at once. A reboot
has ended its runner or its setup, and cloud-init does not repeat a setup that
was interrupted.

## GitHub Actions provider

Uses [actions/scaleset](https://github.com/actions/scaleset), the scale set
client of GitHub. It long-polls, so onejob needs no webhooks or public endpoint.

- Each repository gets its own scale set, all with the same name. Workflows use
  that name in `runs-on`.
- One GitHub App covers all repositories. Installing it on a repository enables
  onejob for it. The App needs read and write access to the administration of
  the repository. GitHub adds read access to its metadata.
- Demand is `TotalAssignedJobs` from the statistics of the scale set. Counting
  individual job messages is unreliable, because GitHub truncates them.
- Scale sets are kept when onejob stops, unlike in the example of GitHub.
- The setup script installs Docker if it is missing and pulls
  `ghcr.io/krystal/actions-runner`. The runner is a container of that image,
  which the script of the runner starts through the Docker of the machine. Only
  the two scripts know about Docker and the image. The setup script skips what
  is already installed, but always pulls the image and copies its files, because
  GitHub gives no jobs to a runner that was not updated
  [within 63 days of a new version](https://docs.github.com/en/actions/reference/runners/self-hosted-runners).
- An upgrade of Docker on the machine could end the container in the middle of a
  job, so the setup script should turn off automatic upgrades.
- A runner has the name of its machine. To retire it, the provider looks it up
  by that name and asks GitHub to remove it. This also works after a restart.
- A runner that was registered but never started is replaced when its machine
  gets another one from the same queue. GitHub refuses to register a name twice,
  so the provider removes the old runner first.
- GitHub allows one session per scale set. If onejob is killed, GitHub refuses a
  new session until the old one expires. That took less than a minute in a test.
  The provider keeps trying.

### Capacity and waiting jobs

Every poll reports the capacity of the scale set. GitHub assigns at most that
many jobs to it, and does not show the others anywhere. When all machines are
taken, the capacity of a queue in the pool is the number of machines that it
holds, so a job that waits would be hidden, and the queue would not get in line.
The provider therefore reports one more than the capacity in the pool. The pool
then sees that the queue waits, but not always how many jobs it has. The others
appear when the capacity rises. That can take another 50 seconds, because the
new capacity is only sent with the next poll.

GitHub does not know that scale sets share machines, so it assigns jobs that
have to wait for one. If no runner takes such a job within 5 minutes, GitHub
cancels the assignment and assigns the job again. If the capacity is too low by
then, it does not, and the job is hidden again. After the third assignment,
GitHub stops canceling. The job then stays assigned, and started at once in a
test when a runner appeared about half an hour later. `TotalAssignedJobs` counts
a job from its first assignment on, also between two of them, unless the job is
hidden again.

### Removing a runner

GitHub refuses to remove a runner from the moment it gives it a job. If GitHub
removes it, the runner never gets one, although its process keeps running until
the machine is deleted. A removed runner that starts later exits at once. Both
answers are definite. All other answers, such as a timeout, are errors.

A runner that finished its job no longer exists, and counts as removed. The name
is looked up in the whole repository. If the runner that is found belongs to
another scale set, the provider leaves it alone and returns an error.

### Runner in a container

The container of the runner uses the Docker of the machine through its socket.
Containers that a job starts are therefore next to the runner and not inside it:

- `/home/runner`, `/opt/hostedtoolcache` and `/tmp` are the same directories on
  the machine and in the container. Docker resolves the paths of a bind mount on
  the machine, so a job could otherwise not mount its workspace or a temporary
  directory.
- The setup script copies `/home/runner` and `/opt/hostedtoolcache` from the
  image to the machine. Container jobs mount some of these files.
- The container uses the network of the machine, so that a job reaches the
  published ports of its containers on `localhost`.
- The container gets the group that owns the Docker socket on the machine.

The container ends after one job. Its exit status is 0 even if the job failed or
the runner was removed, so it says nothing about the job.

## Krystal Cloud provider

Uses [go-katapult](https://github.com/krystal/go-katapult).

- Machines belong to a dedicated virtual machine group, which is how `List`
  recognizes them.
- API tokens cannot be limited to a group, so onejob should have its own Krystal
  organization.
- User data can have at most 102,400 characters. The setup script is part of it,
  and takes a third more space there. Everyone who can read the machine through
  the API can read it.
- The API allows 200 requests per minute. If it rejects a request because of
  that, the provider waits and repeats it.

### Creating a machine

The API answers a request with a build. The machine and its ID appear later,
usually within a minute. `Create` waits until the machine is in the list, but
not until it boots. It returns an error if the build fails. A request whose
answer was lost is never repeated. The machine that it may have created appears
in the list under its name.

`Create` needs a time limit of 90 seconds, because the machine took up to 51
seconds to appear in tests. 60 seconds are enough for `Delete`, because the pool
repeats it. The pool still gives up on every call after 1 minute, which has to
change for this provider.

A machine that is still being built has the state `stopped`, like one that
powered itself off. If the provider reported that, the pool would delete the
machine. It therefore reports a `stopped` machine as pending until it has seen
it in another state, or until the machine is 5 minutes old. All other states are
reported as they are, also for machines of an earlier process. The state of the
build does not help, because it can be complete before the machine starts.

According to the API documentation, a machine can also have the state `failed`.
The provider reports it as stopped.

Machines start from a standard Ubuntu template, and the setup script does the
rest. A new machine is ready for a runner after about 3 minutes. A disk template
that already contains Docker and the image would save an estimated 45 seconds,
but the API cannot create one. The template may become a setting later.

### Listing machines

The list of the organization has neither the state nor the group of a machine,
so each machine needs one more request. `List` returns a machine only if that
answer names the group of onejob. To avoid requests for other machines, onejob
gives its machines an annotation, by which the API can filter the list. The
annotation does not prove anything by itself. A machine that is gone by the time
of the second request is left out.

With a list every 10 seconds, the limit of requests is enough for about 20
machines, with some room for creating and deleting them.

### Deleting a machine

Deleting a machine stops it and moves it to the trash, so `Delete` also purges
that one trash object. It never purges the whole trash. Purging also deletes the
disk and releases the IP addresses.

Deleting a machine that is still being built leaves its disk and an IP address
behind, which may cost money and do not show whose they were. `Delete` therefore
first waits until the provider no longer reports the machine as pending, and
until its build has ended if the provider knows the build. It does not wait for
a machine that is more than 5 minutes old, so that a build that hangs cannot
keep the machine forever. If the time for the call runs out first, `Delete`
returns an error, and the pool tries again.

The API accepts a purge while the machine is still stopping, but the task then
fails and the machine stays in the trash. `Delete` therefore waits for the
result, and repeats the purge until it succeeds.

`List` includes machines in the trash as stopped, so that a deletion that was
interrupted by a restart is completed. The API shows neither the name nor the
group of a machine in the trash, but the list of disks still has its host name.
The provider uses the name of the machine as its host name, and accepts only the
complete format of the names that the pool generates. The prefix `onejob-` is
not enough, because the machine that runs onejob may have it too. All other
machines stay in the trash, which Krystal keeps for 3 days.

### Network

onejob reaches the machines on their public IPv4 addresses. A security group on
the virtual machine group protects them. It has one rule for incoming traffic,
which allows SSH from the machine that runs onejob, and it allows all outgoing
traffic. If onejob runs on a Krystal machine, the rule names that machine
instead of an address.

The group covers a new machine from its first boot, applies to IPv4 and IPv6,
and blocks other runner machines too. IPv6 ping is not blocked. Changes to a
group take up to about half a minute to apply.

A machine without any security group is open to the internet. The provider
therefore checks before each creation that the virtual machine group has one,
and returns an error if not. It does not check the rules, which are up to the
operator.

## Adding a provider

A compute provider must run cloud-init with the user data that it gets, and must
not read or log it. Its machines must be reachable by the access provider. Its
list must include every machine whose creation has returned, with the name that
was requested. It must also include machines whose deletion has not finished,
and those that powered themselves off, as stopped.

A jobs provider needs a setup script, which may be empty. The script is the same
for all machines and contains no credentials, because the compute service and
every job can read it. It should be small, because services limit the size of
user data. The provider also needs a way to count the jobs of a queue, a runner
that exits after one job, and a safe way to remove a runner that has no job.
After a restart, the name of the queue comes from the machine, where a job could
have changed it. The provider must not trust it, and returns an error if it does
not serve that queue.

An access provider supplies the user data that prepares a machine for it and
runs the setup script. It must recognize the machine before it sends a
credential, and a machine whose setup failed must power off. It must record the
queue on the machine before it starts the runner, refuse a second start, and
make sure that the machine powers off when the runner exits or cannot be
started. Checking a machine that has no queue must make every earlier start fail
that is still on its way.

Calls must end when they are told to, because onejob waits for them before it
stops. Settings that only one provider has stay in the configuration of that
provider.

## Open questions

- How long does GitHub keep a job that waits for a machine? Half an hour was
  tested. Machines can be busy for up to 12 hours.
