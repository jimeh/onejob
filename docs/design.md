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
  onejob for it.
- Demand is `TotalAssignedJobs` from the statistics of the scale set. Counting
  individual job messages is unreliable, because GitHub truncates them.
- Scale sets are kept when onejob stops, unlike in the example of GitHub.
- The setup script installs Docker if it is missing and pulls
  `ghcr.io/krystal/actions-runner`. The runner is a container of that image,
  which the script of the runner starts through the Docker of the machine. Only
  the two scripts know about Docker and the image.
- An upgrade of Docker on the machine could end the container in the middle of a
  job, so the setup script should turn off automatic upgrades.
- A runner has the name of its machine. To retire it, the provider looks it up
  by that name and asks GitHub to remove it. This also works after a restart.
- A runner that was registered but never started is replaced when its machine
  gets another one from the same queue.

GitHub does not know that scale sets share machines. If one machine is free, it
may assign a job to several repositories. The extra jobs wait, and GitHub
requeues those that wait too long. Reporting the current capacity in each poll
makes this less likely, but a poll can last about 50 seconds.

## Krystal Cloud provider

Uses [go-katapult](https://github.com/krystal/go-katapult).

- Machines belong to a dedicated virtual machine group, which is how `List`
  recognizes them.
- Deleting a machine moves it to the trash, so `Delete` also purges that one
  trash object. It never purges the whole trash. Purging a machine also releases
  its IP addresses.
- `List` includes machines of the group that are in the trash, as stopped, so
  that a deletion that was interrupted by a restart is completed.
- API tokens cannot be limited to a group, so onejob should have its own Krystal
  organization.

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

- If all machines are taken, the capacity of every other queue is 0. The CI
  system may then not assign them jobs, and the pool cannot see that they wait.
  The queue that holds the machines can get the next one again. Reporting a
  capacity of at least 1 would fix this, but then more jobs wait at GitHub,
  which leads to the next question.
- What does GitHub do with a job after it was requeued three times? To be tested
  with two repositories and `max` set to 1.
- Can a machine in the trash of Krystal still be recognized as one of the group?
  If not, `Delete` and `List` need another way to complete a deletion that was
  interrupted by a restart.
- How long does it take from creating a machine until its runner takes a job?
- Should the disk template already contain Docker and the image of the runner?
  The setup would then take less time, but the template must be kept up to date.
  GitHub stops giving jobs to runners more than 63 days behind a new version.
