# Design

This describes how onejob works and why, for those who change it or add a
provider. It is the source of truth for the behavior of onejob.
[Setup](setup.md), [Operations](operations.md) and
[Configuration](configuration.md) are for those who run it. The project is in
early development, so the interfaces may still change.

| To find out                                                  | Read                                                                                                                                          |
| ------------------------------------------------------------ | --------------------------------------------------------------------------------------------------------------------------------------------- |
| What the parts are and what they are called                  | [Overview](#overview), [Life of a machine](#life-of-a-machine)                                                                                |
| What must never happen to a machine or a job                 | [Rules](#rules)                                                                                                                               |
| How many machines there are, and which job gets the next one | [Pool size](#pool-size), [Retiring a runner](#retiring-a-runner)                                                                              |
| What a restart, a new config or an outage changes            | [Restart](#restart), [Reading the config again](#reading-the-config-again), [When a compute service is down](#when-a-compute-service-is-down) |
| How the process starts, stops and tells what it does         | [Daemon](#daemon), [Status and health](#status-and-health)                                                                                    |
| How one service works                                        | [Access over SSH](#access-over-ssh), [GitHub Actions](#github-actions-provider), [Krystal Cloud](#krystal-cloud-provider)                     |
| What another provider has to do                              | [Adding a provider](#adding-a-provider)                                                                                                       |

## Overview

```text
GitHub repo A ──┬─ jobs.Provider ─┐        ┌─ compute.Provider ─┬─ machine
GitHub repo B ──┘                 ├─ pool ─┤                    └─ machine
GitHub org ─────── jobs.Provider ─┤        │
GitLab project ─── jobs.Provider ─┘        └─ compute.Provider ─── machine
```

- A **jobs provider** connects onejob to a CI system. It offers runner sets,
  reports how many jobs each queue has, and prepares runners that take exactly
  one job.
- A **runner set** is a kind of runner that a workflow can ask for by its name.
  It says where its machines are created.
- A **queue** is the smallest scope that a runner can be registered for, in one
  runner set. At GitHub that is one repository of a personal account, or a whole
  organization.
- A **compute config** is a named place where machines are created, such as one
  account at a cloud. There can be several, also of the same service. Each has
  its own **compute provider**, which creates, lists and deletes its machines,
  looks at them from the inside and starts runners on them.
- A **variant** is a kind of machine that a compute config offers. Variants
  differ in size, operating system or architecture. The pool only knows their
  names. What they contain is up to the provider.
- A **target** of a runner set is a compute config and one of its variants.
- A **machine** is whatever runs one runner and is then deleted. At first that
  is always a virtual machine.
- The **pool** decides how many machines exist, where they are created and which
  queue gets one. It contains nothing specific to a CI system or compute
  service.

There is one pool for everything, because the limits and the order of the
waiting queues apply across all runner sets and jobs providers.

### Virtual machines

A compute provider for virtual machines has two parts, which
`internal/compute/vm` combines:

```text
                          ┌─ vm.Driver ────── creates, lists and deletes machines
compute.Provider ── vm ───┤
                          └─ access.Provider ─ prepares, checks and starts a runner
```

- A **driver** is specific to a cloud. It creates a machine with cloud-init user
  data and reports its address.
- An **access provider** makes the user data and reaches the machine at its
  address. The first one uses SSH.

The pool knows nothing about user data, addresses or SSH. A provider that needs
something to reach a machine returns it with the machine as a handle, which the
pool passes back without looking at it. A running machine that has no address
yet is reported as pending.

## Daemon

`onejob run` reads the config, puts the parts together, takes the lock that is
described below, begins to answer for its [status](#status-and-health), and then
runs the pool and all jobs providers. Next to them, it
[prepares and checks](#checks-at-the-start) each compute config at Krystal. A
problem there is logged and stops nothing. Nothing contacts a service before the
whole config is valid. `onejob check` does the same up to the lock. It works
offline and changes nothing, so it can run next to the daemon. It does not ask
the services, because a request cannot show that a token may create and purge
machines, and the log of `run` shows wrong settings, missing scopes and refused
requests within seconds.

**One process.** While it runs, onejob holds a lock (`flock`) on the file that
has the SSH key, which is the config file if the key is in there. That key
identifies the installation, so no other setting is needed. A second process
fails before it sends a request. Without the lock, it would delete the idle
machines of the first one. The lock is only a guard against an accident, and has
limits:

- It does not help if the processes run on different computers.
- A copy of the key file is another file. A second process with a copy of the
  whole directory is therefore not stopped either.
- If the file cannot be locked for another reason, such as a file system without
  locks, onejob logs a warning and goes on.
- A file that is replaced by renaming another one over it is a new file. Many
  editors do that to a config. onejob only locks the new file when it
  [reads the config again](#reading-the-config-again), and until then a second
  process can start. A key file of its own is therefore better.

**Stopping.** After SIGINT or SIGTERM, nothing new is started. onejob ends once
the calls in progress have ended, and jobs that run go on. The next process
takes the machines over, as described under [Restart](#restart). Further signals
change nothing, because ending at once could cut the creation of a machine or
the start of a runner in half. That is so until the process has ended, so that a
late signal does not change the exit status either. SIGPIPE is ignored, because
onejob would otherwise end in the middle of a call when nobody reads its log
anymore. SIGHUP does not stop onejob either, but makes it read its config again.

If a jobs provider ends although it should run, its queues would get no machines
without a word. onejob then logs an error, stops in the same way, and exits with
1, so that a supervisor starts it again.

### Config file

The config is one file in YAML or TOML. Both have the same structure. The
parsers only turn the file into maps, lists and values, and `internal/config`
reads those. The two formats can therefore not differ in what they accept.

- The settings of a service are in a table with its name, such as `krystal`, and
  there is no `type` setting. Another service gets a table of its own, and what
  it does not know is an error.
- Unknown, repeated and missing settings are errors, and so are values of
  another type. All problems that `internal/config` finds are reported at once.
  The parts then check their own settings.
- Aliases and merges of YAML are errors. TOML has neither, and the parser does
  not notice a setting that one of them repeats.
- Errors never show a secret setting, the text around a syntax error, a value of
  the wrong type or the path of a secret file that cannot be opened. Names,
  repositories and images can be in an error, as they are in the log.
- Someone can put a secret in the wrong place. The name of an unknown setting is
  therefore only shown if it cannot be one. A name that is up to the operator
  and a text setting that is not a secret must not have a line break or the
  start of a PEM block, and the error does not show them. A token in such a
  place looks like any other name, so an error can show it.
- If there is a compute config at Krystal, `allowed_sources` needs an IPv4
  prefix, because onejob reaches those machines over IPv4.
- `docs/onejob.schema.json` describes the config to editors. It is written by
  hand, and onejob does not use it. It never rejects the content of a config
  that onejob accepts, but it can accept more. Tests compare it with what
  `internal/config` reads, and fail if only one of them has a setting or
  requires it.
- Each secret is in the config or in a file of its own. If others have access to
  such a file or its group can change it, onejob logs a warning.

The times of the pool that only tune how it works, such as the time between two
lists, are not in the config file.

### Reading the config again

After SIGHUP, onejob reads the config and all files that it names again, and
applies what has changed. What did not change goes on: sessions with the CI
system stay open, idle machines stay, and jobs run on. This happens in the
following order:

1. onejob reads the config. The log has an error for each problem.
2. The parts are built and check their settings as at the start, without any
   request.
3. The SSH key must be the same one. Its public key identifies the installation,
   so with another key, onejob could not reach its machines and may not find
   them. This is the only setting that needs a restart.
4. onejob locks the file with the key, if that is another file now. If another
   process has it, that is an error.
5. The pool checks its settings, also against what it still has from before.
6. Everything is applied in one step, while the pool does nothing else. The
   providers get their new settings in the same step. A machine is therefore
   never created with parts of two configs, and a jobs provider cannot report
   the demand of a queue whose runner set the pool does not know yet.
7. New jobs providers start, and the groups and settings at Krystal are
   [prepared and checked](#checks-at-the-start) where something changed. If the
   address of the [health check](#health-check) changed, onejob listens there
   and not on the old one anymore.

The first five steps change nothing. If one of them fails, the whole config is
refused and the old one stays in use, because a part of a config could be
something that nobody wanted. The sixth step cannot fail. Nothing waits for a
service, so a service that is down delays neither this nor a stop. A wrong token
or name therefore shows in the log afterwards, as after a start.

The log then has the line `the new config is in use` with the settings that
changed, but never with a value, or says that nothing changed. If the config is
refused, each problem has an error that says so, and `onejob status` shows them
until another config was accepted. Only one config is read at a time. Signals
that arrive meanwhile lead to one more round after it, and none begins once
onejob stops. onejob does not watch the files, because it cannot know when
someone is done with changing them.

**Runner sets and limits.** They apply at once. If a `max` is lower, machines
that are not needed are deleted and jobs are left to finish. A `max` of 0
[pauses](#pausing-a-compute-config) a compute config. A lower `max_lifetime`
applies to existing machines, and is the only change that can interrupt a job. A
runner set with a `max` that gets another compute config [waits](#restart) until
that one was listed successfully. If its token is wrong, the whole set gets no
machine until someone corrects the token or removes the target.

**Machines that no queue got yet.** Each is replaced if a new machine of its
runner set and variant would be different now: with another setup script, which
has the image of the runner, or with other settings of the variant or the
compute config. Until such a machine is gone, it counts towards every `max`, but
not as one to come for a job. If its runner is being prepared while the config
changes, the runner is not started. A start that was sent already goes on. A
machine whose target was removed from the runner set is deleted too, and so is
one whose compute config gets a `max` of 0, even if that is raised again at
once.

**Failures.** A change can be the fix for what failed. The pool therefore
forgets the [failures](#choosing-a-target) of the targets of a compute config
whose provider was replaced or whose `max` is 0, and those of a runner set whose
setup script changed.

**Compute configs.** If settings for Krystal, `allowed_sources` or `port`
changed, a new provider [takes over](#taking-over-from-another-driver) the
machines. Otherwise the one that runs stays. The order of `allowed_sources` has
no effect. The place of the machines cannot change under the same name, because
onejob would forget the machines in the old place or exceed `max`. At Krystal
that is the organization and the `group`. Give the config another name instead:
onejob then empties the old one while it uses the new one.

**What is removed** is not forgotten, as described under
[Restart](#what-is-not-configured-anymore). A new name whose tag is the same as
that of something that was removed is refused, because their machines could not
be told apart.

## Status and health

`onejob status` shows an operator what onejob does, why jobs wait, and which
machines may cost money for nothing. A health check over HTTP tells a supervisor
or an alert whether onejob works. Both only look. They never change what the
pool or a provider does, and they send no request to a service.

### Where the status comes from

The state is collected when someone asks for it, from one part after another:
the daemon, the pool, the jobs providers and the compute providers. Each has a
lock of its own and returns a copy at once, and no two locks are held together.
The same state answers everyone for a second, and there is only one collection
at a time. The number of those who ask therefore does not matter to the pool.

The number of running jobs of a queue is the number of its machines that have a
runner. This is correct after a restart too, before the jobs provider has
reported the demand of the queue.

The number of waiting jobs needs that demand, and 0 always means that there are
none. Until the provider has reported the demand, and after it gave it up
because the CI system did not answer for long, the number is not known. The text
then says `unknown`. The jobs providers are asked before and after the pool,
because this can change in between. A number is only shown if the demand was
known both times.

The number of a runner set is always the sum of the numbers that are shown for
its queues, and not known if none of them has one. If only a part of them has
one, the text has a plus sign, such as `1+` or `0+`. If a provider does not tell
about its queues, its runner sets always have a number.

The reasons why jobs wait come from the same code that decides where machines
are created, so they cannot tell another story. The jobs and compute providers
can say more about themselves, as described under
[Adding a provider](#adding-a-provider).

Errors of calls to services are in the status, as they are in the log. These are
left out:

- Secrets and scripts, which are not in the log either.
- Errors of a check of a machine, because they can have output of the setup
  script. The status only says that there is one in the log.
- The name of a queue that only the machine knows, unless the jobs provider
  serves a queue of that name for the same runner set. This happens after a
  restart, and a job can write any name there. The status then says `unknown`.

Every name and error is cleaned on both sides: control characters, line breaks
and other characters that are not visible are replaced. No text can therefore
control the terminal. One with more than 300 characters loses its middle,
because an error ends with its cause. In the sentence about a problem, each name
and each error is cut on its own, so that it always says what failed and why.
The sentence as a whole has a limit of 4000 characters, which none reaches. It
only protects the command from an answer of something else.

### How `onejob status` finds the process

`onejob run` listens on the Unix socket `status.sock` in a directory of its own,
`/tmp/onejob-UID-HASH`. UID is the number of the user, and HASH comes from the
absolute path of the config. Only this user can open the directory and the
socket.

- The name only depends on the user and on the path that `--config` has. The
  command never reads the config or a secret. It therefore works in a terminal
  for a process that systemd runs, and also while the config is broken, which is
  when it is needed most.
- The path must be the same one. Links are not followed, because a config can be
  a link whose target changes.
- The directory is locked for as long as onejob listens. Only the process with
  that lock makes or removes the socket, so a second one with the same config
  leaves it alone. What is left of a process that was killed is used again.
- If onejob cannot listen, it logs an error, goes on, and tries again every 10
  seconds. Its machines need it more than anyone needs the status.
- `/tmp` must be the same one for both. With `PrivateTmp=` in systemd or in a
  container, run the command in the same namespace.
- Another user of the computer can make the directory first. onejob then does
  not use it and logs an error. This only keeps the status from working.

The command gets JSON over HTTP, waits for at most 5 seconds and refuses an
answer of another format. `--json` shows that JSON. Its field `format` is 1.
Fields and codes of problems can be added without another format, so a program
has to ignore those that it does not know. Every other change gets another
number. The text of a problem and the output without `--json` can change at any
time.

A field that is missing is not known or does not apply. This can happen to every
field except for `format`, also to one that other answers have, and is no other
format. For example, `waiting` is missing if the number of waiting jobs is not
known. Version 0.1.0 wrote 0 then. The `waiting` of a runner set is the sum of
those in `queues`, and is missing if all of them miss it. Only a jobs provider
that does not tell about its queues has a 0 there without any queue.

onejob answers until the calls in progress have ended, so the status also shows
what a stop waits for. A config that was refused is in the status until another
one was accepted.

### Health check

With the setting `health.address`, onejob answers `GET` and `HEAD` requests for
two paths. The answer is 200 with `ok`, or 503 with `fail`, and says nothing
else.

**`/livez`** is for a supervisor that starts onejob again. It fails if the pool
has not ended a turn for a minute. A turn usually comes every 10 seconds and
never waits for a service, so slow calls, a slow start, a reload or a service
that is down cannot cause this. It does not fail while onejob stops. The answer
needs no lock, so it also comes if onejob hangs. It does not notice the
following:

- A call to a provider that never ends although its time is up. If that is a
  list, `/readyz` fails.
- A stop that hangs. How long it may take is up to the supervisor.

**`/readyz`** is for an alert. It fails if `/livez` does, or if one of these
lasts for 5 minutes:

- The machines of a compute config cannot be listed. It only counts while a
  runner set uses the compute config and its `max` is not 0. The time begins
  again when it is used again. Pausing it while its service is down therefore
  ends the alert.
- A jobs provider gets no answer at all from its CI system. One queue that works
  is enough, so a repository that GitHub refuses is no outage while another one
  works. The time begins with the last answer, or with the first request of the
  queue that is last in the slow start, if that is later. Until then, all that
  have asked could be ones that GitHub refuses. An outage while repositories
  still wait for their first request is therefore found later: up to about 7 and
  a half minutes after a start with 60 queues, and 14 and a half with 200. Each
  new queue begins the time again. A change during the slow start puts new
  queues at the end of the line, where those that they replace still count, so
  several changes add up. Without any queue, the time begins when the list of
  repositories fails, or with the last answer for a queue if that is later.

Once onejob stops, it asks no service anymore, and the silence after that is no
outage, here and in the status. An outage from before the stop is still shown.
Only a list of machines that was in progress can still end it.

Do not let a supervisor restart onejob because of `/readyz`. A restart does not
repair a service. A pool that is full, a config that was refused and a machine
that cannot be deleted are only in the status.

An address that is in use keeps onejob neither from starting nor from using a
new config. onejob logs an error, shows it in the status, and tries again every
10 seconds. A host name is refused, because looking it up would wait for a
service. An IPv4 address does not listen on IPv6.

There is no encryption and no password, and everyone who can reach the address
can ask. Each request has little time, and there are at most 64 connections at a
time. Someone who keeps all of them busy makes the check fail, so that a
supervisor restarts onejob. Use an address that only the supervisor can reach,
such as `127.0.0.1`.

## Life of a machine

1. The pool creates a machine for a runner set, on one of its targets. The
   machine runs the **setup script** that the jobs provider has for the runner
   set. For GitHub, that script installs Docker and pulls the image of the
   runner.
2. The pool checks the machine until the setup succeeded. Then the machine is
   idle. The jobs provider can get a [note](#notes-of-the-setup-script) from the
   setup script now. The CI system does not know about the machine, so it can
   still serve any queue of its runner set. It never serves another set, because
   the setup script and the variant can differ.
3. The pool gives the machine to a queue, and asks the jobs provider for a
   runner. In one step, the machine records the queue and then starts the script
   of the runner.
4. The runner takes one job. It runs detached from the connection to onejob, so
   that onejob can restart without interrupting the job.
5. The machine powers off when the runner exits, and the pool deletes it.

### Notes of the setup script

The setup script can leave a short note for the jobs provider that wrote it,
such as when the [image of the runner](#age-of-the-image) was made. It writes
the note to the file whose path is in the variable `ONEJOB_NOTE`. The check of
the machine returns it, and the pool passes it on without looking at it, so the
pool needs to know nothing about images.

- The provider gets the note once for each new machine, when that becomes ready.
  It also hears about a machine without a note.
- A note never changes what happens to a machine. One that is missing, longer
  than 1 KiB, has a NUL byte or cannot be read counts as no note, and the
  machine is ready anyway.
- No job can have written the note. It is read before the machine gets a queue,
  and only from machines that the running process created. What a found machine
  says is ignored, because it may have had a job.
- It is always from the setup script that the runner set has now. If the config
  has changed so that no queue may get the machine, its note is ignored too.
- It is text from a machine anyway. The provider must validate it, and neither
  the pool nor an access provider puts it in the log or in an error.

Both sides are optional. A script must also work without the variable, because a
compute provider may not support notes.

## Pool size

There are two kinds of limits:

- Each compute config has a `max`. It is the number of its machines that may
  exist in total. It can be 0, which [pauses](#pausing-a-compute-config) the
  compute config.
- A runner set can have a `max` too, over all its targets. Without one, only the
  compute configs limit it.

The number of machines is also the number of jobs that can run at the same time.
A runner set also has a `min`, the number of idle machines to keep waiting. The
default is 0. The pool wants this many machines for each runner set, as far as
the limits allow:

```text
target = demand of all its queues + min
```

Idle machines count towards every `max`, but are used first, so they do not
reduce the number of concurrent jobs. At full load there are fewer than `min`
idle machines. Machines that are not needed are deleted, those that still boot
first. A `min` above the limits is an error. If a compute config of the runner
set has a `max` of 0, only the `max` of the set counts for that, because nobody
knows what the other one was before.

The pool keeps idle and booting machines for as many jobs of a queue as waited
at any time in the last minute, without those that got a machine since, even if
fewer seem to wait now. They may be needed after all:

- A job ended. The demand falls some seconds before the machine powers off.
  Until then, that machine seems to cover a job that still waits, and the one
  that boots for that job seems to be one too many.
- The demand was too low for a moment. GitHub sometimes reports this for a job
  that waits for 5 minutes, as described below.

Otherwise a job could lose its machine again and again, and wait for the next
one to boot. The machine of a canceled job therefore stays for up to a minute
more, and another runner set may have to wait that long for its place.

For the same reasons, the queue also keeps its place in the line described
below. It loses the place once it gets a machine, or after a whole minute in
which none of its jobs waited.

The rule does not help if the number is too low for a whole minute. A job that
waits can then still lose its machine, and gets another one:

- So many jobs end that there is always one whose machine still runs. In a
  simulation in which 40 jobs ended within 2 minutes, about one of 40 jobs that
  waited lost its machine.
- A compute service cannot be listed for about a minute after a job ended, so
  the pool does not see that its machine is off.

A machine **covers** one job of the queue that it was given to. A queue with
more jobs than machines waits in line. There is one line for all runner sets:

- A queue joins the end of the line when a job waits. It keeps its place while a
  job of it waited at any time in the last minute, but it does not hold up the
  others while none waits. Jobs providers must never report a demand that is too
  low for a whole minute, so a queue whose jobs always waited never loses its
  place. The cost is that a job can be canceled and replaced by another one of
  the queue within a minute. A provider only reports a number, so this looks the
  same, and the new job takes over the place for one turn. A job that ended can
  leave a place behind in the same way, if the pool sees that its machine is off
  before the demand falls. The queue then seems to have one more job that waits
  for a moment.
- Machines that the pool finds after a restart and that have a runner of the
  queue only count for as many of its jobs. If others wait, the queue keeps its
  place.
- The queue that has waited longest gets the next machine of its runner set.
- It then goes to the end of the line if it still waits. A queue with many jobs
  does not take two machines in a row while others wait.
- A failed attempt also uses up the turn. If a machine fails and its runner set
  has no target that works at the moment and has not failed, all queues of the
  set that have a place go to the end of the line, also those without a job that
  waits right now. Otherwise broken targets would keep the first place, and
  nobody else could use the compute config that they share.
- A queue that cannot get a machine, because its targets are full or do not
  work, keeps its place but does not block the queues behind it.
- If the jobs provider cannot prepare a runner for a queue, the next queue of
  the runner set gets the machine. The failed queue is tried again after 10
  seconds.

Machines are created in the same order, one for each queue and round. A job
takes precedence over the `min` of other runner sets. If a compute config is
full, the pool makes room: it deletes one machine there that its own runner set
does not need for a job, and then creates one for the job that waits. Of the
machines to come, a job needs the one that is ready first. The pool does this
once for each place that is missing, and not if a machine there is being deleted
anyway or if the runner set of the job is at its own `max`. If that deletion
fails, the pool gives up another machine.

Something that keeps failing must not take places from what works again and
again. This applies to a queue for which no runner could be prepared, and to a
target of a runner set that does not work. For 10 minutes after the failure:

- They only get a place that is free and that no other job can use. The pool
  makes no room for them.
- A queue that failed keeps the idle machines of its runner set, but they can be
  deleted to make room for the job of another queue.

After 10 minutes, the queue or the target has its normal turn again, however
busy the others are. If it fails once more, the next 10 minutes begin. For a
queue, they end early once a runner could be prepared. A target can have to wait
longer if its runner set has a better one, as described below.

### Choosing a target

The targets of a runner set are tried in order. The next one is used if a target
is full or does not work. A target on a compute config with a `max` of 0 is left
out, as if the set did not have it. A target does not work if

- its compute service cannot list its machines at the moment, or
- it failed: a machine could not be created there, disappeared or stopped before
  it was ready or while its runner was prepared, was not ready in time, or did
  not start its runner.

The pool remembers failures for each runner set, because the setup script can be
the cause. For each job, it does the first of these that is possible:

1. Use a target that has not failed and has room.
2. Make room on a target that has not failed.
3. Try the targets that failed but are not avoided anymore, the one that failed
   longest ago first. Use it if it has room, or else make room on it. A free
   place on another one does not come first, because the target that failed
   longest ago might then never get its turn.

After a failure, the runner set **avoids** the target for 10 minutes. This time
doubles with each failure in a row, up to 160 minutes. Failures while it is
avoided do not count for that. While the set has another target that works at
the moment, it does not use an avoided one, even if the other one is full.
Otherwise a job could always have a machine to come on a target that never
works, and not get the next free place on the one that works.

If all targets are avoided, those that failed more than 10 minutes ago are used
as in step 3. If there is none, a job can use a free place on a target that
failed more recently. After these jobs, the queues that failed recently can use
a free place in the same way. Machines for `min` come last. They also only use
free places: first on the good targets of all runner sets, then on those that
step 3 allows, and last on those that failed recently. The runner set whose last
failure is the oldest comes first.

A target works again once a runner was started on it. A machine that is ready
does not prove that, because the start can still fail. The success ends the row
of failures of the target. The other targets of the runner set that are not
avoided anymore then count as good again, so that the preferred target is used
again after a while. If it still does not work, it is avoided for longer.

A change of the config can end all this early, as described under
[Reading the config again](#reading-the-config-again).

A creation or a build that fails usually fails again. Such a target also rests
for 2 minutes after the failure, and until the failed machine is deleted. If
that machine cannot be deleted, the target can be used again 10 minutes after
its creation. A runner that starts on an older machine does not end the rest,
because it does not prove that another machine can be created. After all other
failures, the target can be used again at once if it has a free place that no
other job can use.

If a machine could not be created, it is usually not known whether it exists.
Creating another one at once could make two for one job. The machine therefore
counts as one to come for 2 minutes, and only then does the job get another one.
It keeps its place in every `max` until a list that began at least 2 minutes
after the failure does not have it. If it is found, it is deleted and never
used, and the job gets another machine at once. If the provider is certain that
there is no machine, for example because the service refused the request, the
next target is used at once.

A machine that stops before it was ever ready failed to build or to run its
setup script, and is deleted too.

### When a compute service is down

One service that does not work must not hold up runner sets that can use another
one. Nothing new is created on a service whose last list failed, and existing
machines there stay as they are. After the list has failed for 1 minute, the
pool stops relying on what it knew:

- A machine that still boots there does not count as one to come. The job gets a
  machine on another target. Once the service works again, the pool deletes the
  one that is not needed.
- A job that ended there does not show, because the machine still seems to run.
  If the demand stays the same, another job waits for nothing. The pool
  therefore asks the jobs provider about each runner there once a minute, as
  described below. A runner that is done or has no job is removed, and its job
  gets another machine. A runner that has a job is left alone.

An idle machine there is still used, because it can work although the service
does not answer. If its runner does not start, the job gets another machine. All
these machines count towards the limits until they are gone.

### Pausing a compute config

A compute config with a `max` of 0 is paused, for example because its service
has a problem. Nothing is created there, and it is emptied as if all targets on
it had been removed:

- Jobs are left to finish. Machines that no queue got are deleted at once, also
  those for `min`. They count towards every `max` until they are gone.
- A machine that is being created is deleted once it is there. The job does not
  wait for it, and gets a machine on the next target at once, unless the runner
  set is at its own `max`.
- If a creation that began before fails later, that does not count as a failure.

The machines are listed as before, and the settings are still
[checked](#checks-at-the-start), so that nothing has to be prepared once `max`
is raised. The target then starts without the failures from before the pause.

If all compute configs of a runner set are paused, its jobs wait. Its queues
keep their place in the line and do not block others. The log has one warning
for the runner set as soon as a job waits. After a start, this is not before the
first lists have ended and the machines that were found have been checked,
because the job may already have a machine. The warning is repeated after a
restart, or if the set had a compute config in between that was not paused.

Once no machine is left, the log says once that the compute config can be
removed, and `onejob status` shows it. This is not before `ready_timeout` after
the start or after the last moment at which it could get a machine, which is
usually the pause, because a machine can appear late. Raising `max` and setting
it to 0 again starts that time again, but another change of the config does not.

### Capacity

The pool also tells the jobs provider the **capacity** of each queue: how many
jobs it may have, given the machines that other queues hold. This is the number
of machines that the queue has, plus the places that are free on the compute
configs of its runner set, up to the `max` of the set. A compute config that was
never listed since onejob started does not count, and one with a `max` of 0 has
no free place. Several queues can count on the same free place, so it is a hint
and not a reservation.

Machines that are being deleted count as free, because a deletion usually ends
before the next poll does. If it keeps failing, the capacity is too high until
it succeeds.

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
  again. Until then the machine is neither deleted for this nor counted as
  spare. It stays until it stops or is too old, and a job on it goes on. The log
  has one warning for each machine, and another one if the reason changes or if
  the call fails again after a success.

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

Every change of onejob must keep these rules. The times are defaults of the
pool. The 5 minutes until the warning about a machine that is not ready are half
of the time that it may take.

- **Never more than `max` machines,** in a compute config or a runner set. Only
  the pool creates and deletes machines, and it makes those decisions one at a
  time. Machines count until they are deleted, including those that are still
  being built. There are three exceptions:
  - After `max` was lowered there can be more. Jobs that run already are left to
    finish, and nothing is created until there is room.
  - If onejob is killed while it creates a machine, that machine may appear only
    after the next process has looked. Then there can be one too many for a
    short time for each such call. It is deleted once it was checked. Preventing
    this needs a database or a pause at every start.
  - If a restart takes a target away from a runner set with a `max`, a machine
    of the set that still runs there may be found late, and the set has one too
    many until it is gone. The same happens if a change of the config takes a
    target away whose compute config could not be listed since onejob started.
    Waiting for it would stop the set for as long as that compute config does
    not work.
- **Never start more than `max` jobs,** in a compute config or a runner set.
  This follows from the limits on machines, because the pool only uses machines
  that it created below them. It also gives no machine to a queue while `max`
  others have a runner or may have one, without those that are being deleted.
  This matters if a compute provider does not list a machine for a while. The
  pool checks it again right before it starts a runner, because it can find such
  a machine while the runner is prepared.
- **Never reuse a machine.** One that was given to a queue is only ever deleted,
  even if its runner did not start.
- **Never use a machine for another runner set.** The set is decided when the
  machine is created, and is part of its name.
- **Never use a machine of an earlier process.** The pool gives a machine to a
  queue only if the running process created it. A job with root access can
  change or remove the record of the queue on its machine. Without this rule,
  that machine could get the runner credential of another repository. A machine
  that the pool finds without a queue is therefore deleted once it is ready. A
  job that removes the record only loses its own machine. One that records
  another queue gains nothing: it can only name one of the same runner set,
  which has no runner of this name, so the machine is deleted. The cost is that
  idle and booting machines are replaced after a restart. It is small, because
  `min` is 0 by default.
- **Never leak a machine.** At startup and every 10 seconds, the pool lists the
  machines of every compute config, also of one that was removed while onejob
  runs and may still have machines. It deletes those that are stopped, and those
  older than the maximum lifetime of 12 hours. A failed deletion is repeated
  until it succeeds. The log has an error for each failure. If the provider is
  certain that the deletion is on its way and only needs more time, the pool
  logs that as information for the first 10 minutes, and as an error after that.
- **Never delete a machine that may have a job.** The pool deletes a machine
  that was given to a queue only if it is stopped, if its runner was removed, or
  if it reached the maximum lifetime. The lifetime is a hard limit and the only
  case in which a job is interrupted, unless the job changed the record of its
  queue, or its repository is only known by a
  [name that another one got](#limits-when-something-changes).
- **Never start a job on an old machine.** An idle machine is replaced when it
  is 4 hours old. Preparing a runner can take a while, so the pool checks the
  age again right before it starts the runner, and also that the machine has not
  stopped. A job that starts at once then has at least 8 hours. A job that a
  waiting runner picks up later has less.
- **Never wait for a broken machine.** A new machine that is not ready after 10
  minutes is replaced, and the pool logs a warning. This does not apply to
  machines of an earlier process, because they may have a runner. One that never
  becomes ready keeps its place until the maximum lifetime, unless someone
  deletes it at the compute service. The cause may be a firewall or a wrong
  port. A compute provider can therefore give a reason why a machine is not
  ready. If all checks of 5 minutes in a row had one, the pool logs the last one
  as a warning, for new machines and for those of an earlier process. A machine
  normally answers after about 100 seconds, so this causes no false alarm. The
  reason is also in the warning about a machine that was not ready in time. It
  is not in the one about a machine that stopped, because the cause is then its
  setup and not the connection.
- **Never interrupt a job by restarting.** Before a machine starts a runner, it
  records locally which queue it was given to. After a restart, the pool finds
  the machine again and reads that record. A machine with a queue covers one job
  of that queue, and is left to finish if its runner has a job. One without is
  deleted. Until the check succeeds, the machine is left alone and counts
  towards every `max`, because it may have a runner. See [Restart](#restart) for
  what waits for it. When onejob stops, it first waits for the calls in
  progress, so that no start is cut in half.
- **Never trust an old answer.** A list of machines can be older than a creation
  or deletion that ended meanwhile. A machine that is missing from it is only
  forgotten if the list began at least 2 minutes after the machine was created.
  While a runner is being started, its machine is never forgotten.
- **Never delete what onejob did not create.** Compute providers only list
  machines of their own compute config, such as those with a mark that only this
  installation sets. Two compute configs must never cover the same machines,
  because each of them would count and delete those of the other. The same is
  true for two installations.
- **Keep credentials off the machines.** They never get the API token of the
  compute service or the key of the GitHub App, only a runner credential that is
  valid for one job.

## Restart

The compute service is the source of truth for which machines exist, and each
machine for the queue that it was given to, so there is no database. The SSH key
must survive a restart. Only one onejob process may run per installation, which
a [lock](#daemon) enforces on the same computer.

**Names.** A machine is called `onejob-<config tag>-<set tag>-<random>`. The
first tag is made from the name of the compute config, the second one from the
names of the jobs provider and the runner set. Both have 8 characters, and the
random part has 12. A tag is a hash, so names of any length and with any
characters fit into the name of a machine. onejob does not start if two tags are
the same. `internal/compute` defines the format, and it must stay compatible.

The name tells the pool which jobs provider and which runner set a machine
belongs to. It comes from the compute service, so a job cannot change it. The
record on the machine only has the name of the queue. A job can forge that
record, but only name another queue of the same runner set.

**Waiting.** A job that seems to wait may already run on a machine that the pool
does not know yet. After a restart, a runner set therefore gets no machine, and
none is created for it, until

- the first list of every compute config that it uses has ended, successfully or
  not,
- every running machine of the set that was found has been checked once, and
- every compute config that it uses was listed successfully, if the set has a
  `max`. Its machines there could already reach the limit.

Other runner sets do not wait for this. A list or a check that hangs is given up
after 1 minute. An unreachable service therefore delays a runner set without a
`max` by at most 1 minute, and so does a machine that does not answer. If a
machine with a job of the set is found later, the queue has one too many for a
while, and the pool retires it. A runner set with a `max` waits until all of its
services have answered. This includes one with a `max` of 0, because its
machines count towards the limit of the set. If that one cannot be listed after
a restart, remove the target from the set, which can then have
[too many machines](#rules) for a while. Once it was listed, it does not hold up
the set anymore, even if its service fails later.

The same applies after a [change of the config](#reading-the-config-again) for
the compute configs that the runner set has then. If it loses one whose first
list has not ended, it also waits for the end of that list, successful or not.
This is the same if the compute config was removed, or if the runner set was
removed and is back.

A change can make a set with a `max` wait for a list while a runner is being
prepared, because the set gets its first `max` or another compute config. If the
set still waits when the runner is ready, the runner is not started and its
machine is deleted.

### What is not configured anymore

It matters whether onejob runs when something is removed, because only the
process that had it in its config knows about it. Renaming something is the same
as removing it.

**While onejob runs,** it goes on with what was removed until nothing is left of
it:

- A queue has a demand of 0. Jobs are left to finish, and the jobs provider can
  still be asked about the runners that wait. It removes them after a minute, as
  for [every queue with too many](#retiring-a-runner).
- This also applies to all queues of a runner set or a jobs provider. Machines
  that no queue got are deleted at once. If the runner set is back later, its
  machines that still have a job count towards its `max`.
- A compute config gets no new machines and is emptied. It is listed until it
  has no machine left, and for at least `ready_timeout`, because a machine can
  appear late. If the log said before that it can be removed, one more list that
  begins after the removal is enough. The log then says that no machine is left.
  If the config is back before that, it goes on with the machines that are left.

**While onejob is down,** the next process does not know what was removed. If it
was a repository, its runners are treated like all others that are found. If the
jobs provider does not know the queue or cannot reach it at the CI system, it
returns an error. Then the machine stays until it powers off or reaches the
maximum lifetime. The log [says so once](#retiring-a-runner), and the status
shows it after half of `ready_timeout`.

If it was a runner set or a jobs provider, its machines belong to no runner set.
One without a queue is deleted. Nobody can be asked about the runner of the
others, so they are left alone until they power off or reach the maximum
lifetime. They count towards the `max` of their compute config. A runner that
still waits for a job holds its machine for that long, so it saves money to
delete such machines at the compute service. If the runner set is back in the
config, also while onejob runs, the machines belong to it again.

### Removing a compute config

A running onejob empties a compute config that is removed from its config. But
after a restart, nothing lists the machines of a config that is not there. They
would run and cost money until someone notices. onejob logs a warning when such
a config is removed, unless it was empty as described below, and another one if
it stops before no machine is left. Then put the config back until the log says
that it can be removed, or delete its machines at the compute service.

To remove one so that a restart or a crash in between does no harm, as
[Operations](operations.md#remove-a-compute-config) also describes:

1. Set its `max` to 0, [apply](#reading-the-config-again) that, and keep
   everything else. This [pauses](#pausing-a-compute-config) the config.
2. Wait until the log or `onejob status` says that the config can be removed.
   This happens once no machine is left, and not earlier than `ready_timeout`
   after the start or the first step, which is 10 minutes by default.
3. If an earlier process was killed while it created a machine, look at the
   compute service. That machine may still appear later.
4. Remove the config and all targets on it in one change, because a target on a
   config that is not there is an error. What it made for itself at the service
   stays, such as the [groups at Krystal](#groups).
5. Keep its token valid until the log says that the config has no machine left,
   which is a few seconds later. onejob lists the machines once more.

Step 4 needs a config that is valid without it. A runner set needs another
target or goes too, a jobs provider needs a runner set, and `min` must fit the
limits that are left. At least one compute config must stay, so the last one
keeps its `max` of 0, or onejob is stopped.

A compute config that no runner set uses is emptied in the same way, whatever
its `max` is.

A variant can be removed as soon as no runner set uses it, because the pool does
not need it for machines that exist.

### Known limits

- Machines that wait for their deletion at a service that is down hold places in
  their runner set too, if that has a `max`.
- A machine that boots when its service goes down holds its places until it was
  not ready for 10 minutes, and then until it can be deleted.
- If it is unclear whether a creation failed, the job waits for as long as the
  call may take and 2 minutes more, even if another target is free. If the
  runner set has a `max`, the machine that may exist also holds a place in it
  until its service can be listed again. A set that is full waits for that.
- If a service goes down, its idle machines are tried one after another. Each
  attempt can take more than a minute to fail, so a job waits longer the more
  idle machines there are.
- While the pool prepares a runner for a queue, the machine for it does not
  count as one to come. If this fails, another queue of the runner set gets that
  machine. If the pool already made room for the other queue, the queue that
  failed can get that place. This can cost another runner set an idle machine
  each time, and its next job then waits for a new one.
- A job can wait very long if the target that works is always full with jobs
  that take hours, and another target of its runner set never works. When a
  place is free, it can have a machine to come on the broken target, or just
  have lost its place in the line there.
- If a compute config is full for days and the preferred target of a runner set
  never works, the same queue of the set can get the machine there each time
  that the target is tried again. The jobs of that queue then hardly run, while
  the other queues of the set are not affected.
- If the list of a service fails for a minute and works again, over and over, a
  machine that boots there is replaced each time and then used again. Another
  runner set can lose an idle machine each time.
- A runner that ends at once without a job looks like one that worked. Its
  target does not count as failed, and the next one is not tried. The job still
  waits, so the pool creates and deletes one machine after another. The setup
  script for GitHub therefore checks the image of the runner, as
  [described below](#setup-of-a-machine). It cannot notice everything, such as a
  version of the runner that GitHub does not accept anymore.

## Access over SSH

This is how onejob reaches virtual machines. A machine needs Linux with systemd,
cloud-init, OpenSSH, nftables, Bash, coreutils and util-linux. This is tested on
Ubuntu 24.04. onejob logs in as root and sends a small Bash program with every
call, so nothing of onejob is installed that could have another version after an
upgrade. The machine keeps its state in `/var/lib/onejob`. Only the format of
those files must stay compatible.

**Identity.** onejob has one Ed25519 key, which the operator creates. onejob
does not do it, because with a key that is created silently, a wrong path or a
missing mount would leave all running machines unreachable without a word. The
host key of each machine is derived from that key and the name of the machine,
and is part of its user data. onejob therefore knows which host key to expect,
also after a restart, and never trusts an unknown one. This matters because
addresses are reused, and a start sends a credential. A job can read the user
data of its own machine. It finds the host key of that machine and the public
key of onejob there, which do not help to reach or impersonate another machine.
Users of the API of the compute service can read them too, but they can already
delete or replace the machine. If the key is lost, no existing machine can be
reached, and the compute provider may not recognize them anymore, such as
[the one for Krystal](#ownership).

**Setup.** The setup script runs once, as root, and the machine records its exit
status. The machine is not ready before that status is 0. If the script fails,
the check returns an error with the status, which the pool logs. The machine
powers off 30 seconds later, and its target rests as after a failed build. It
also powers off if the status cannot be recorded, such as when the script filled
the disk. The output of the script goes to `/var/lib/onejob/setup.log` on the
machine. That file is gone with the machine, so the error also has the last
lines of it. After a restart, onejob can find a machine whose job forged a
failed setup. The error therefore has at most 10 lines and 1000 bytes of the
output, without control characters and on one line. No other error has text from
a machine.

**Note.** The setup script finds the path `/var/lib/onejob/note` in
`ONEJOB_NOTE`, where it can leave a [note](#notes-of-the-setup-script). The
check of an idle machine prints the note, a NUL byte and then that the machine
is idle. An answer about a queue ends with a NUL byte. It can therefore never
look like one about an idle machine, whatever a startup file of the shell prints
in front of it.

**Firewall.** From outside, a machine only accepts connections to its SSH port,
and only from configured addresses. There is no default for them. A family
without an address has no open port. They are the addresses that the machine
sees, so after any address translation. onejob opens the configured port, but
does not make sshd listen on it.

Each machine loads an nftables table of its own early during boot, before sshd
and Docker start. It sees packets before Docker redirects them, so it also
covers published ports. Replies, neighbor discovery and DHCP still work.

Every network interface that exists at that moment is outside. One that appears
later is inside if it is virtual, such as a bridge of Docker, and traffic from
it is not filtered. A network card that is added later is outside too. A setup
script or job must not connect the network card to a new virtual interface, or
traffic from outside gets past the firewall. Examples are a bridge with the card
in it, a VLAN on it, and a Docker network of the type macvlan or ipvlan.

If the table cannot be loaded, the machine powers off before the setup script
runs. The table is loaded again after the setup script, in case that removed it,
and the machine does not become ready if this fails. The nftables service of the
distribution removes all tables when it starts or stops, so a drop-in for it
loads this one again.

Two limits are accepted. If the address of onejob changes, it cannot reach the
machines that exist, and each stays until it stops or reaches the maximum
lifetime. If onejob cannot connect to a machine, the check therefore gives a
reason that names the port and what to look at: the allowed sources and the
firewall of the compute service. And a job has root, so it can remove the
firewall of its own machine.

**sshd.** A file in `/etc/ssh/sshd_config.d` allows root to log in with a key,
and turns passwords off. It wins over most settings of other files there, but
not over a `Match` block in a file that sorts before `00-onejob.conf`.

**Claim.** A start that was sent before a restart can still be on its way.
Checking a machine that has no queue therefore also claims it for the new
process, so that the old start fails. Otherwise its job would be interrupted,
because the pool deletes the machine. Each process has a random token, and gets
another one if the allowed sources or the port change while it runs. The check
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

**One boot.** The first boot records the name of the machine on its disk, before
anything else. A machine that finds its own name there boots a second time, and
powers off at once. A reboot has ended its runner or its setup, and cloud-init
does not repeat a setup that was interrupted.

**Used disks.** If `/var/lib/onejob` exists without the name of the machine, the
disk is from another one. This is also so if the directory is missing, but not
the file for sshd that every first boot writes. Someone made the disk template
from a machine of onejob, which may have run a job. The machine must then never
get a runner, and the operator has to see why. Powering off at once would only
show that it stopped. It therefore behaves like a machine whose setup failed:

1. It deletes what the other machine recorded, and records a failed setup with
   the reason as its output. Its own name comes last. If it loses power before
   that, the next boot refuses the disk again, and never takes it for a clean
   one.
2. It loads its firewall and starts sshd, but does not run the setup script.
3. The check returns the reason, which the pool logs, and a start fails.
4. It powers off after 30 seconds, as after any setup that failed.

A machine that loses power right after it created the directory ends here too,
so the reason names both causes. The cost is that a refused machine runs for
about a minute. It has no credentials and never gets any. What is left of a job
on the disk can run in that time, such as a container that restarts by itself.
Powering off at once would not prevent that for a disk that someone manipulated,
because its own services can start before cloud-init.

### Script for a disk template

`onejob template-script` prints a script with which an operator prepares a new
machine for a [disk template](disk-templates.md). Nothing in onejob depends on
it. The jobs provider has the part that is worth keeping on the disk, which for
GitHub is its [setup script](#setup-of-a-machine), and the SSH provider the part
about the machine. No interface has it, because onejob does not make templates
itself.

- All work is in a function that the last line calls, so a file whose end is
  missing does nothing.
- It changes nothing before all checks have passed. The computer that runs
  onejob can be an Ubuntu machine at the same cloud. The script therefore needs
  the host name as an argument, which its error does not show, and refuses a
  computer on which onejob runs.
- It refuses a machine that onejob used. It cannot clean one, because a job with
  root can have changed anything.
- It removes the logins, and resets cloud-init, so that a machine from the
  template is a new one for it. Before that it says what happens, and from then
  on it needs no connection. It powers the machine off itself, because nobody
  can log in afterwards. If this part fails, it leaves the machine on and says
  that it must not be used.
- The file `/etc/machine-id` is emptied, and the copy of D-Bus removed. With the
  copy, every machine gets the old ID again. `cloud-init clean --machine-id`
  would make the next boot a first boot for systemd, which then turns on
  services that are off in Ubuntu, such as the one of nftables.

## GitHub Actions provider

Uses [actions/scaleset](https://github.com/actions/scaleset), the scale set
client of GitHub. It long-polls, so onejob needs no webhooks or public endpoint.

- What a provider serves is a list of repositories, all repositories of an
  account that it discovers, or a whole organization, as described
  [below](#choosing-what-to-serve).
- A queue is one repository or one organization, and one scale set in it. That
  scale set has the name of the runner set, which workflows use in `runs-on`.
- Each operator has a GitHub App of their own. For repositories, it needs read
  and write access to their administration. For an organization, it needs read
  and write access to self-hosted runners. GitHub adds read access to metadata.
- The name of a queue is the name of its repository in lower case, such as
  `octo/alpha`. If only the spelling in the configuration changes, onejob still
  recognizes the queues of machines that it finds after a restart. If the
  provider discovers the repositories, the ID of the repository follows, such as
  `octo/alpha#123`. A queue then belongs to one repository for good. For an
  organization it is the name of the organization in lower case, such as `octo`.
  If a [group](#runner-groups-and-public-repositories) is configured, `@` and
  its escaped name in lower case follow, such as `octo@big%20builders`.
- Demand is `TotalAssignedJobs` from the statistics of the scale set. Counting
  individual job messages is unreliable, because GitHub truncates them.
- A runner has the name of its machine. To retire it, the provider looks it up
  by that name and asks GitHub to remove it. This also works after a restart.
- A runner that was registered but never started is replaced when its machine
  gets another one from the same queue. GitHub refuses to register a name twice,
  so the provider removes the old runner first. If GitHub says that the old
  runner has a job, the provider returns an error instead.

### Choosing what to serve

There are three ways, and each provider uses exactly one. Names such as
`DiscoverPublic` are those in the Go code. In the config file, the same setting
is called `discover_public`.

- `Repositories` lists repositories. They can belong to several accounts.
  Installing the App on another repository does not enable onejob for it. An
  empty list is an error.
- `Discover` names an account. It serves the repositories of that account that
  the App is installed on, and notices changes while onejob runs.
- `Organization` names an organization. One scale set and one session for each
  runner set serve all its repositories, however many there are.

Use `Organization` for an organization. GitHub has no runners for a whole
personal account, so that one needs one of the other two. Prefer the list.
`Discover` is meant for a small number of repositories. It is not well suited
for many, because each one needs its own scale sets, sessions and connections,
even if it never has a job, and it takes longer until all of them are served, as
described [below](#growth-and-limits-of-github). The provider logs a warning if
there are more than 60 queues.

### Finding the installation

GitHub gives tokens to an installation of the App on an account. Its ID is not
in the configuration, because it changes when the App is removed and installed
again. The provider asks for it with the key of the App, right before each
request for a token:

| Way            | Request                                   |
| -------------- | ----------------------------------------- |
| `Repositories` | `/repos/OWNER/NAME/installation` for each |
| `Discover`     | `/users/ACCOUNT/installation`             |
| `Organization` | `/orgs/ORGANIZATION/installation`         |

GitHub documents the second one for users. It also answered for an organization
in a test.

- The ID is not kept. If the App was installed again, the next token is for the
  new installation, and no queue has to wait for the lookup of another one.
- The provider never asks for all installations of the App. Everyone can install
  a public App, so that list can have accounts that the configuration does not
  name, and it grows with them.
- The answer must name the account of the configuration. GitHub follows a
  repository that moved to another account. Such an answer, and one without a
  valid ID, counts as a status 404.
- If the lookup fails, the request for the token fails in the same way. What the
  provider does about [errors](#sessions), rate limits and
  [runners to remove](#removing-a-runner) is therefore the same for both. No
  failure ends onejob, and none says anything about a runner, so the pool keeps
  the machines. This also applies right after a restart.
- No answer of `api.github.com` says anything about a runner, whatever is in it.
  Only the Actions service does.

**Renamed accounts.** GitHub does not find an account by its old name, and
another account can take that name. If its owner then installs the App too,
onejob serves that account. Without `Discover`, it also takes the machines from
before for machines of that account, and can delete them together with their
jobs. Others can only install a public App, so the App should be private. The
provider cannot notice this, because the configuration only has the name.

### Repositories

`Discover` skips public repositories. Everyone can propose a change to one, and
its workflow may then run on a machine. GitHub recommends self-hosted runners
only for private repositories. `DiscoverPublic` turns them on. Without it, a
public repository is only served if `Repositories` lists it too. Internal ones
do not count as public.

With `Discover`, archived and disabled repositories are never served, not even
if they are listed, because they cannot run jobs. If `Repositories` has a name
that the installation has no access to, the provider logs a warning once and
does not serve it. A name that belongs to another account is an error. There is
no list of exceptions. The installation of the App can exclude repositories, and
so can using `Repositories` alone.

**Reading the list.** With `Discover`, the provider asks GitHub for all
repositories of the installation when it starts, and again 90 seconds after each
answer. `DiscoverInterval` changes that time, to 10 seconds or more. It first
looks up the installation and requests a new token that can only read metadata.
The list has pages of 100 repositories, which are read one after another. After
an error, the provider tries again after 1 second, which doubles up to 1 minute,
or waits for as long as a rate limit lasts, but at most 1 hour. Until the first
list was read, no repository is served.

A request that fails changes nothing. Neither does an answer that lacks the
number of repositories or the list. An answer is complete if all pages have the
same number of repositories, as many different ones were found, and every entry
has all that the provider needs. What an incomplete answer says about a
repository still counts, but nothing is missing because of it. The provider logs
a warning when this starts.

**When a repository is gone.** The provider stops serving a repository after two
complete answers in a row that do not have it. If the repositories change while
the pages are read, one may move to a page that was read before. This is an
assumption about GitHub, which does not document it. Everything else applies at
once: a repository that is new or back, or was renamed, archived, disabled or
made public.

When a repository is not served anymore, its sessions are closed first. Then the
demand of its queues is 0, so the pool takes back the runners that wait. Runners
with a job are left to finish.

**Renames.** GitHub keeps the ID of a repository when its name changes, so the
provider knows that it is the same one. The name of its queues changes, because
the library needs the new one. The provider closes the sessions, reports a
demand of 0 for the old queues and opens new sessions for the new ones. The
scale sets survive a rename. A repository that moves to another account leaves
the installation.

GitHub redirects the old name until another repository gets it. That one has
another ID and therefore its own queues, so the pool never mistakes the machines
of one for those of the other. The library only knows the name, so the provider
requests its tokens for the ID of the repository. If the name moved and no list
showed it yet, GitHub refuses the requests with such a token, instead of
answering for the wrong repository.

**Removing runners.** The pool can ask about a runner whose repository is not
served anymore, or has another name now. The ID in the name of the queue decides
which repository that is, and the name before it is ignored. This also works
after a restart, because a machine records the name of its queue. If GitHub says
that it knows no runner of this name, that is about the repository in which the
runner was registered.

The provider asks GitHub even if the repository is archived, public or gone.
Otherwise its runners that wait would hold their machines for up to 12 hours.
Whether GitHub removes runners from an archived repository is not known. If it
refuses, the answer is an error like any other. Until the first list was read,
every question gets an error. The pool asks again after 10 seconds.

The [interface](../internal/jobs/jobs.go) wants an error for a queue that was
never served, because a job can forge the name of the queue on its machine.
Answering for repositories that are not served anymore is still safe, because
only an ID that GitHub listed since onejob started counts. Everything else gets
an error without a request. A forged ID can only lead to another repository of
the installation, which has no runner of this name. The job then only loses its
own machine, as with a repository that is served. The same is true for the names
of repositories and organizations that were in the configuration since onejob
started, see [below](#when-the-settings-change).

### Runner groups and public repositories

Each scale set of an organization is in a group of runners, and the group
decides which repositories can use it. The provider uses the default group,
whose ID is 1, or the one that `RunnerGroup` names. All runner sets of a
provider are in the same group. Another group needs another jobs provider.

The provider looks up a group by its name before each lookup of a scale set, and
does not remember its ID. If there is no such group, it returns or logs an error
that says so. It never creates a group, and never uses another one instead. An
answer that has another name or no valid ID is an error too.

GitHub keeps public repositories out of a group until an owner of the
organization lets them in. Everyone can propose a change to a public repository,
and its workflow may then run on a machine. When a worker opens its first
session, the provider therefore asks GitHub about the group, with a token that
can only read self-hosted runners. If public repositories can use the group, it
logs a warning. It does not refuse to work, because that was a decision of an
owner, and someone can change the group after any check. The check runs beside
the sessions, and nothing waits for it. If it fails, the provider logs that and
checks again after 15 minutes, or later if GitHub asks for that.

### Growth and limits of GitHub

With R repositories that are served and S runner sets, there are Q = R x S
queues. For an organization there are only S, and nothing below grows with its
repositories. Each has a scale set, a session and a poll that is always open.
Queues do not share connections, so each has at least one, and about 3 while it
opens a session. A poll that finds nothing takes 50 seconds, so a queue makes
about 72 an hour. They go to the Actions service, and GitHub does not document
whether it has limits.

Requests to `api.github.com` count towards the limits of the installation. The
lookup of the installation uses the key of the App instead of a token, and
GitHub does not document what it counts towards. These numbers include it:

| Purpose                             | Requests                                                                             |
| ----------------------------------- | ------------------------------------------------------------------------------------ |
| List of N repositories (`Discover`) | 40 x (2 + N / 100, rounded up) an hour, so 120 for up to 100, at 90 seconds          |
| Queue                               | 4 when it starts, and 4 whenever its token expired, whose lifetime is not documented |
| Check of the group (`Organization`) | 3 for each runner set when it starts, and every 15 minutes while it fails            |
| Queue that GitHub refuses           | about 4 attempts an hour                                                             |
| Runners to remove from such a queue | 1 attempt a minute for the queue, mostly 1 to 3 requests                             |

GitHub documents these limits, and that they can change:

- 5,000 requests an hour for an installation, and 50 more for each repository
  above 20, up to 12,500.
- 100 requests at the same time.
- 900 points a minute, where most requests that change something cost 5.
- In general, 80 requests a minute and 500 an hour that create content. Whether
  the requests for tokens count as such is not documented.

**Pace.** The first attempts of the queues are therefore spread out, whatever
the provider serves. 10 queues can start at once, and then one every 3 seconds.
An attempt costs 3 requests of 5 points each and the lookup, which costs 1. It
is up to 7 requests of 5 points if it fails, because the library repeats
requests. 20 queues a minute are 320 to 720 points. The last queue starts after
about 3 x (Q - 10) seconds:

| Queues | Last one starts after |
| ------ | --------------------- |
| 60     | 2.5 minutes           |
| 200    | 9.5 minutes           |
| 900    | 45 minutes            |

Attempts after an error do not wait for this, so queues that fail cannot hold up
others. After an outage that lasts longer than the tokens, all queues ask for
new ones at once. From about 60 queues on, GitHub may limit that. The queues
then wait for as long as GitHub says and try again.

Applying a list takes time in proportion to N + Q. If there are too many queues,
serve fewer repositories, with `Repositories` or in the installation of the App.

### Limits when something changes

These are accepted:

- Without `Discover`, only the name of a repository is known. If another one
  gets the name while the first one still has machines, onejob cannot tell them
  apart. A machine can be deleted together with its job, and jobs of the new
  repository can wait until the machines of the old one are gone. Do not use
  such a name again while jobs run.
- Another way to choose what to serve, another account for `Discover`, another
  organization and another group change the names of the queues. If this changes
  while onejob runs, the provider can still be asked about the runners from
  before. After a restart it only knows the new names, and returns an error for
  them. Their machines then stay until they power off or reach the maximum
  lifetime, and count towards `max`. So do not restart onejob before they are
  gone. The same happens if a group or an organization gets another name.
- Between `Repositories` and `Discover`, a repository keeps its scale sets, but
  its queues get other names. The demand of the new ones includes the jobs that
  run, so the pool creates one machine too many for each of them. The same
  happens if a jobs provider gets another name, or if a repository moves from
  one jobs provider to another.
- The scale sets from before stay too. GitHub does not document which one gets a
  job if a repository and its organization both have one with the same name. A
  job that goes to the old one waits for a runner that does not come. Delete the
  old scale sets, or give the runner sets new names.
- After a rename, the demand of the new queue includes the jobs that run, but
  their machines count for the old one. The pool creates one machine too many
  for each of these jobs, until they end. A restart does not change that.
- If a repository is gone, or the App is not installed anymore, GitHub cannot be
  asked about its runners once the token of the queue expired, or after a
  restart. Machines whose runner waits then stay until they reach the maximum
  lifetime.
- A public repository that `Repositories` lists has to be renamed there too.
- The scale sets of a repository that is not served anymore stay, and jobs for
  them wait.
- A repository that becomes public is still served until the next list, or for
  as long as GitHub does not answer. A runner that waits already can take a job
  until the pool has removed it.

### When the settings change

There is one provider for each name in the config, for as long as onejob runs.
It [takes over](#reading-the-config-again) new settings without ending:

- Queues that are served before and after the change keep their sessions. New
  ones start at the [pace](#growth-and-limits-of-github) of all others, also if
  the provider is still starting. A queue that is not served anymore gets a
  demand of 0 once its session is closed.
- Repositories and organizations stay known if they were in the configuration,
  or in a list of GitHub, since onejob started. So do runner sets. The provider
  can therefore [remove the runners](#removing-a-runner) of all of them, even if
  they are configured in another way now or the jobs provider was removed. The
  name of a queue comes from the machine, so it is only compared with those
  names. Every other name gets an error without a request.
- Another private key of the same App closes no session. Each queue keeps its
  token until that expires, and the next request for one uses the new key.
  Queues that wait after an error try again at the usual pace, and so does the
  removal of runners, because the key may have been the problem.
- Another client ID is another App, so all queues that are served need new
  sessions, at the usual pace. They keep their demand until then, for at most 5
  minutes, like a queue whose GitHub [cannot be reached](#sessions). What is not
  served anymore is still asked about with the old App, because the new one may
  not be installed there.
- With `Discover`, the provider requests the list again at once, and ignores the
  answer to a request from before. `DiscoverPublic` and `Repositories` already
  apply to what the last list said, so a public repository is not served for
  longer than it should be. With another account, no repository is served until
  the first list.

### Scale sets

The provider creates a scale set if the repository or the group of the
organization has none with the name of the runner set. It uses an existing one
as it is. The scale sets that it creates turn off updates of the runner, because
the image decides its version.

The provider does not remember the IDs of scale sets, but looks them up by name.
If someone deletes a scale set, the next session creates it again. Preparing a
runner never creates one.

Scale sets are never deleted, unlike in the example of GitHub. Jobs that wait
while onejob is stopped are still there when it starts again. The scale sets of
a repository or organization that is not served anymore, or of a runner set that
was removed from the configuration, stay too. Jobs for them wait for a runner
that does not come, until someone deletes the scale sets at GitHub.

### Sessions

Each queue has its own session with GitHub, and nothing that happens to one
affects the others. It also has its own client of the library, because all calls
of a client wait while one of them gets a new token. After any error, the
provider closes the session, waits and opens a new one. The wait begins at 1
second and doubles up to 1 minute. It starts at 1 second again after a poll that
found nothing, or whose message was handled and acknowledged. If GitHub limits
the rate of requests, the provider waits for as long as GitHub asks, but at most
1 hour.

If GitHub refuses a request with the status 401, 403, 404 or 422, and it is not
a rate limit, the wait doubles up to 15 minutes. Some queues never work, perhaps
because Actions is turned off for the repository, and they should not use up the
requests that all queues share. The cost is that a queue can take up to 15
minutes to notice that it has access again.

GitHub allows one session per scale set. If onejob is killed, GitHub refuses a
new session with the status 409 until the old one expires. That took 43 to 73
seconds in tests, so about a minute. The provider tries again every 10 seconds.
A second onejob with the same configuration never gets a session while the first
one runs, and logs a warning each time. GitHub gives the same answer in both
cases, so the error names both causes, in the log and in the status.

While GitHub cannot be reached, the demand of the queue stays as it was, because
the pool deletes booting machines as soon as the demand falls. After 5 minutes
without a new session or a successful poll, the provider reports a demand of 0
once, if it reported one before. Otherwise a repository or organization on which
the App is not installed anymore would hold machines forever. This happens
between two attempts, so it can take a few minutes longer. Runners with a job
are not affected, because GitHub refuses to remove them, or cannot be asked. The
next session reports the demand again.

### Calls and errors

The library repeats a request up to 4 times if it could not be sent, or if
GitHub answers with a server error or a rate limit. This includes requests that
change something, so an answer can be about an earlier attempt whose own answer
was lost:

- The name of a runner can be taken by the runner that the first attempt
  registered. It is replaced like any other that never started.
- A runner can be gone because the first attempt removed it. It counts as
  removed.

The library can also wait for a token that another call of the queue requests,
without noticing that its own call was canceled. The provider then returns
without it.

If nothing arrives on an HTTP/2 connection for 30 seconds, the provider sends a
ping, and closes the connection if there is no answer within 15 seconds.
Otherwise a connection that died silently would get every new request of the
queue, and fail it, for many minutes.

Errors of the library can contain credentials: the URL of the message queue, or
parts of an answer that could not be decoded. The provider replaces every error
by one of its own. It says what failed and has the HTTP status, the network
error or the time that a rate limit lasts, but no URL and no text from GitHub.
For a queue that cannot get jobs, the status leaves out that time, because it
has the time of the next attempt. The error of a runner that cannot be removed
leaves it out too, because the pool logs every text that is new. If GitHub
refuses a request, the error also says to check where the App is installed, its
permissions and the name in the configuration.

### Capacity and waiting jobs

Every poll reports the capacity of the scale set. GitHub assigns at most that
many jobs to it, and does not show the others anywhere. When all machines are
taken, the capacity of a queue in the pool is the number of machines that it
holds, so a job that waits would be hidden, and the queue would not get in line.
The provider therefore reports one more than the capacity in the pool. The pool
then sees that the queue waits, but not always how many jobs it has. The others
appear when the capacity rises. Until then, the number of waiting jobs in the
status is too low. That can take another 50 seconds, because the new capacity is
only sent with the next poll.

GitHub does not know that scale sets share machines, so it assigns jobs that
have to wait for one. If no runner takes such a job within 5 minutes, GitHub
cancels the assignment and assigns the job again. If the capacity is too low by
then, it does not, and the job is hidden again. After the third assignment,
GitHub stops canceling. The job then stays assigned, and started at once in a
test when a runner appeared about half an hour later. `TotalAssignedJobs` counts
a job from its first assignment on, unless the job is hidden again. GitHub can
send the canceled and the new assignment in two messages, though. The number was
then too low for 0.2 seconds in a test. The pool allows for that by keeping the
machines and the place of the queue in the [line](#pool-size) for a minute after
the demand falls.

### Removing a runner

GitHub refuses to remove a runner from the moment it gives it a job. If GitHub
removes it, the runner never gets one, although its process keeps running until
the machine is deleted. A removed runner that starts later exits at once. Both
answers are definite, because GitHub names the reason in them. All other answers
are errors, such as a timeout, a rate limit, or a status 404 or 409 that does
not name the runner or its job.

A runner that finished its job no longer exists, and counts as removed. The name
is looked up in the whole repository or organization. If the runner that is
found belongs to another scale set, the provider leaves it alone and returns an
error. It does the same if the scale set of the queue does not exist.

The pool asks about each machine every 10 seconds until it gets an answer. If
GitHub [refuses](#sessions) a request, the provider returns the same error
without a request for the next minute, for all runners of the queue. If GitHub
limits the rate of requests, it does so for as long as GitHub asks, but at most
1 hour. Then a single call at a time tries again, once a minute, until GitHub
answers. The error stays the same until the reason is another one, also if it is
another request that fails for it. So the log has one warning for each machine
and reason, and the status always shows the reason. A new private key in the
config ends the wait early, and a late answer to a request with the old key does
not start another one. GitHub answers with the status 422 if the provider
requests a token for a repository that is gone. This is an assumption.

### Setup of a machine

The runner is a container, which the script of the runner starts through the
Docker of the machine. Only the setup script and the script of the runner know
about Docker and the image. The setup script does the following, and fails if
one of these steps does, except for the fourth one:

1. It turns off the daily upgrades of packages. An upgrade of Docker could end
   the container in the middle of a job. If an upgrade runs already, the script
   waits for its end, because stopping its unit would not stop the upgrade.
2. It installs Docker from the packages of Ubuntu if there is no `docker`
   command.
3. It pulls the image. It does this even if the machine has one, because GitHub
   gives no jobs to a runner that was not updated
   [within 63 days of a new version](https://docs.github.com/en/actions/reference/runners/self-hosted-runners).
4. It leaves a [note](#notes-of-the-setup-script) that says when the image was
   made, for the warning [below](#age-of-the-image).
5. It copies the files of the runner from the image to the machine, with their
   owners. It deletes the directories first, because a disk template can have
   files of an older runner.
6. It starts the runner like for a job, in the same kind of container, but only
   asks for its version. The output must have a line that is only a version.

The last step is there because of a runner that cannot start. Its script would
end like one that had a job, and the pool would create machine after machine.
Now the setup fails, the error has the reason, and the target rests. The exit
status is not enough, because `run.sh` hides most failures. This finds a missing
file or library, an image for another architecture, a user that the runner
refuses, and an entrypoint that does not run its command. It does not find a
runner whose version GitHub refuses, because that one starts and then ends
without a job. To notice it, a machine would have to report how its runner
ended, and the interfaces have nothing for that yet. A
[note](#notes-of-the-setup-script) cannot tell it, because it is only read
before the machine gets a queue.

The script never restarts the machine or a service, and does not change the
firewall.

On a machine from a [disk template](disk-templates.md), every step runs too, and
only the second and third one have less to do. The script does not skip the copy
of files that are there already. To do that safely, each machine without a
template would have to write several hundred MB to its disk before it goes on,
to save those with one less than 2 seconds. The
[script for a template](#script-for-a-disk-template) therefore removes the files
after the setup.

Each runner set can name its image. The default is
`ghcr.io/jimeh/onejob-actions-runner:latest`, which is made in
[its own repository](https://github.com/jimeh/onejob-actions-runner).
[Configuration](configuration.md#image-of-the-runner) describes its tags. An
image needs:

- the runner in `/home/runner`, with a `run.sh` that prints the version of the
  runner on a line of its own if it gets `--version`,
- a default user other than root, because the runner refuses to start as root,
- Bash,
- no entrypoint, or one that runs the command that it gets,
- a Docker client, if jobs use Docker, and
- the tool cache in `/opt/hostedtoolcache`, if it has one.

The script of the runner contains its credentials. It passes them to the
container in an environment variable, so that they are not in the arguments of
any process.

### Age of the image

Once an image gets no updates anymore, its runner gets no jobs some weeks later,
and nothing would say so before that. The provider therefore warns if the image
that a new machine pulled was made more than 30 days ago. That leaves about a
month before GitHub may stop giving jobs to the runner. It is only a warning,
and the machine is used like any other.

- The setup script notes the time at which the image was made, as Docker knows
  it. The provider only accepts a single time in the format of RFC 3339. A time
  in the future or before 2020, when GitHub had no such runners, counts as not
  known. Reproducible builds have such times, mostly in 1970 or 1980. Without a
  known time, there is no warning.
- The age is the time from then until the machine was ready, by the clock of
  onejob. It does not grow after that, because nothing is known about the image
  since.
- The status has one problem for each runner set whose last new machine had an
  old image. It ends with the next machine whose image is newer or of unknown
  age, or when the image of the runner set changes or the runner set is removed.
- The log has one warning when this begins, and another one after 24 hours or
  more if a new machine still has an old image. An image that is old, then new
  and then old again within that time causes no second one. The time begins
  again when the image of the runner set changes, and after a restart.

onejob does not ask the registry. That would need another connection and the
credentials for it, and would say what a tag has now and not what a machine
pulled.

These limits are accepted:

- The machine that became ready last counts, also if it pulled the image before
  another one did. If a runner set has machines of several architectures and the
  image is only old for one of them, the problem can come and go. The log still
  has at most one warning a day for the runner set.
- Some builds set the time to that of a commit. Such an image can look older
  than it is.
- Without a new machine there is no new information. The status therefore says
  how long ago the machine pulled the image.

### Runner in a container

The container of the runner uses the Docker of the machine through its socket.
Containers that a job starts are therefore next to the runner and not inside it:

- `/home/runner`, `/opt/hostedtoolcache` and `/tmp` are the same directories on
  the machine and in the container. Docker resolves the paths of a bind mount on
  the machine, so a job could otherwise not mount its workspace or a temporary
  directory.
- The setup script copies `/home/runner` and `/opt/hostedtoolcache` from the
  image to the machine, because the directories of the machine hide those of the
  image. Container jobs also mount some of these files.
- The container uses the network of the machine, so that a job reaches the
  published ports of its containers on `localhost`.
- The container gets the group that owns the Docker socket on the machine.

The container ends after one job. Its exit status is 0 even if the job failed or
the runner was removed, so it says nothing about the job.

## Krystal Cloud provider

Uses the client and the build spec of
[go-katapult](https://github.com/krystal/go-katapult).

The provider implements the driver for virtual machines. The package and the
disk template of a machine belong to the variant. Both are permalinks.

- Each compute config has a virtual machine group and a security group. The
  provider makes both, unless the config names a [group](#groups).
- API tokens cannot be limited to a group, so onejob should have its own Krystal
  organization. The provider also reads the trash and the disks of the whole
  organization.
- [Setup](setup.md#krystal-cloud) lists the scopes that the token needs.
- User data can have at most 102,400 characters. The setup script is part of it,
  and takes a third more space there. Everyone who can read the machine through
  the API can read it.
- Some answers contain the user data or the initial root password. The provider
  never decodes them.
- An error contains the status and the code of an answer, the scopes that the
  token lacks, and those reasons that are known not to quote the user data, such
  as an unknown package. If there is another reason, the error only says so.

### Name of a machine

The provider creates each machine with three annotations. `onejob` holds the tag
of the compute config, and `onejob-name` the complete requested name, which is
the name of the machine in all results. `onejob-installation` holds the
**installation tag**, which is made from the public SSH key of onejob and has 16
characters. Annotations are only visible and changeable through the API, so a
job cannot change them. Later versions must keep all three.

The host name and the display name at Krystal are the same as the requested name
at first. If someone changes the host name, the annotations stay as they are,
and the provider still recognizes the machine. It only uses the host name for a
machine in the trash that it does not know, as described under
[Listing machines](#listing-machines). Krystal keeps the host name unique, but
not the annotation, so the provider tells machines apart by their IDs.

### Ownership

A machine belongs to the compute config if `compute.IsName` accepts the name in
its annotation `onejob-name`, and if one of these is true:

- Its annotation `onejob-installation` has the tag of this installation. It does
  not matter in which group the machine is.
- The config has a `group`, and the machine is in it.

The machine that runs onejob has no such name, so it is safe even if someone
puts it into the group.

The first rule keeps two installations apart that have a compute config of the
same name in one organization. It also finds the machines again if someone adds,
removes or changes `group`, or deletes the group at Krystal while machines are
in it. The second rule finds machines that an older version made, which have no
installation tag, and those from before the SSH key changed. Two installations
must therefore never use the same `group`.

Without a `group`, `List` leaves out the machines that have a name of this
compute config but not the tag of this installation, and logs a warning with
their names. It repeats the warning after an hour, for each other tag. They
belong to another installation, or are from before the key or `group` changed,
and onejob never deletes them. Two installations in one organization should use
different names for their compute configs, because each one asks for the details
of the machines of the other.

To take a machine away from onejob, remove its annotation `onejob-name` and
change its host name. Moving it to another group is not enough. The host name
matters because it is all that is left in the trash, as described under
[Listing machines](#listing-machines). The installation does not show there. If
two installations have a compute config of the same name, one of them can
therefore complete a deletion that the other one began. This is accepted,
because such a machine was deleted already.

### Groups

Without a `group` in the config, the provider has a virtual machine group and a
security group of its own. Both have the name
`onejob-<config tag>-<installation tag>`, by which it finds them again. The name
must stay compatible. There is no record of them anywhere else, so do not rename
them.

The provider prepares them when onejob starts, when the settings change, and
before it creates a machine:

1. It looks for the virtual machine group, and creates it if there is none.
   Krystal allows several with the same name. The provider then uses the oldest
   one. `segregate` is off, because it may limit where machines can be built.
   Krystal does not document what it does.
2. It does the same for the security group, whose name is unique at Krystal. The
   group is associated with the virtual machine group, blocks all incoming
   traffic that no rule allows, and allows all outgoing traffic. If someone
   changed that, the provider changes it back. Other associations stay.
3. It makes sure that the security group has exactly one rule, which allows SSH
   from `allowed_sources`. If that setting or `port` changes, the rule is
   changed when onejob reads the config again or starts. All other rules are
   deleted.

A list that cannot be read is an error, and never looks like a missing group. No
change is repeated if its answer was lost, because the next attempt looks at
everything again. An attempt can therefore end at every point, also with the
process. What it leaves behind is safe, because a security group without a rule
lets nothing in.

A change takes up to half a minute to be in force. The provider creates no
machine until 30 seconds after the last one. They count from the end of the
request, also if its answer was lost, because the change can be made at any time
until then. After the wait, the provider looks at the groups again. This finds a
change that had no effect although the answer said so, and one that someone made
meanwhile. If it has to change something again, it also waits again. Each
request for a machine needs such a look with a good result, also one that is
repeated because of the limit of requests. A look that changed something is not
enough, even if it took so long that the 30 seconds are over when it ends.

The provider does not know about a change of an earlier process. This is
accepted, because a machine has no traffic for about 50 seconds after its
request.

Only one attempt runs at a time, and it takes at most 30 seconds. Calls that
wait for it get its result. But if it fails because the call that started it was
canceled or ran out of time, the next call makes its own attempt. A success
counts for 10 seconds, so that machines that are created together do not each
need the requests. It does not count for later calls if the attempt changed the
security group. If someone deletes the security group or its association between
this check and the boot of a machine, only the
[firewall on the machine](#access-over-ssh) protects it.

The provider never deletes its groups. [Setup](setup.md#groups-at-krystal) says
how to do it.

**With a `group`,** the provider changes neither that group nor its security
group, and does not need the scopes for it. It only checks that the group has a
security group, and returns an error if not. It does not check the rules, which
are up to the operator.

### Checks at the start

A wrong setting would otherwise only show when the first job needs a machine.
When onejob starts, or when the settings of a compute config change, the
provider therefore prepares the groups, whatever `max` is, and also checks that

- the data center exists,
- the organization exists and has the network, in this data center,
- `group` exists, if it is set, and
- each package and disk template exists.

If the provider had to change the security group, it looks at the groups again
at once, without the wait of 30 seconds. The log only says that the groups are
ready if there was nothing left to change.

Each check ends by itself, in one of these ways:

- The setting is wrong: the log has an error with its name and value. No machine
  can be created with it.
- The token lacks a scope that only the check needs: the log says so as
  information. This can happen for `group`, packages and disk templates.
- Krystal refused the request for another reason, with a status from 400 to 499
  and a code: the log has one error, even if several checks get the same one.
- Anything else is not certain, such as a timeout, a rate limit, a server error
  or a change of the security group that had no effect. The log has a warning,
  and the check is repeated after 10 seconds. The delay doubles up to 5 minutes.

A check that has no result after 60 seconds ends as not certain, so that the
others run too. A wrong `data_center` can also show as an error for `network`,
because the network is then in another data center.

What a check found is in the [status](#status-and-health), with the time of the
check if it is not repeated, until Krystal accepts a request for a machine that
proves it wrong. This also applies to a check that began before that and ends
after it. Why the groups are not ready is there in the same way, always with the
time, because a refusal is not repeated before a job needs the next machine.

No result stops onejob or keeps it from creating machines. Machines that run
need the daemon, and other compute configs may work. Krystal refuses a machine
with a wrong setting at once, so the pool uses the next target. Listing and
deleting machines depends on none of this.

### Taking over from another driver

If [new settings](#reading-the-config-again) for a compute config come while
onejob runs, a new driver takes over from the one that runs. Both share what
they know about machines, builds and the last change of the security group, and
only one of them at a time works on the groups. From then on, the old driver
sends no request that changes the groups or asks for a machine, not even in the
middle of an attempt or to repeat one after a rate limit. Otherwise it could set
the rule back, or create a machine with the old settings. Such a creation fails,
with the certainty that there is no machine. Everything else of the old driver
goes on, such as a deletion or the wait for a machine that was requested.

If the old driver is just sending a request for a machine, the new one waits for
its end before it changes the groups, which takes at most 30 seconds. So no
machine is requested while the rule changes, or within 30 seconds after that.

Machines that exist keep the `allowed_sources` with which they were created in
their own firewall, but the security group has the new ones. onejob can only
connect to them from an address that is in both. Jobs go on in any case, because
onejob does not have to reach a machine to notice that it has stopped.

### Limit of requests

The API allows 200 requests per minute. If it rejects a request because of that,
the provider repeats it after 5 seconds, and then after 10, 20 and 40 seconds,
until the time for the call runs out. In tests, the count started again after
about a minute, but Krystal does not say when it does. The growing delay keeps
the repetitions from using up the limit, because each call then sends at most 4
requests per minute. A request for a machine also needs a look at the groups
before each repetition. No other failed request is repeated within a call,
except to look again at a machine that is being created.

A list needs one request for each machine and two more, and a third one if the
trash has a machine that the provider does not know. With a list every 10
seconds, 20 machines need 132 requests per minute. That leaves some room for
creating and deleting them. A look at the groups before a creation needs 3
requests, or 1 with a `group`. That is at most 18 per minute for a compute
config, because a success counts for 10 seconds. Changes are not part of that:
each one is a request, and the second look needs 3 more. The checks at the start
need up to 5 more, once. These numbers are for an organization with at most 100
security groups, packages and disk templates each, because every further page of
a list is one more request. A deletion needs 6 requests per minute while the
machine boots, and 12 while it stops. Deleting 20 machines that boot at the same
time therefore exceeds the limit, and works only because of the delays. Compute
configs that share the limit also share these numbers.

### Creating a machine

The API answers a request with a build. The machine and its ID appear later,
usually within a minute. `Create` waits until the machine is in the list, but
not until it boots. It looks every 10 seconds, which costs no time, because a
machine took 57 to 101 seconds to boot in tests. A look that fails does not end
the call. `Create` returns an error if the build fails. It only returns a
machine that has exactly the requested name.

A request whose answer was lost is never repeated. The machine that it may have
created appears in the list under its name. `Create` is only certain that there
is no machine if Krystal refused the request because of the limit, or with a
status and a code that the API documents together for this request. A validation
error only counts if its reasons can be read and none of them contains the
requested name. If the host name is in use, there may be a machine from an
earlier request.

`CreateTimeout` returns 2 and a half minutes: 30 seconds to prepare the
[groups](#groups), 30 seconds until a change of them is in force, and 90 seconds
for the machine to appear, which took up to 69 seconds in tests. The provider
does not request a machine if less than 90 seconds are left, because `Create`
could end before it appears. If the first look was very slow or the second one
finds something to change, the time may not be enough, and `Create` then fails
without a machine. The pool gives up on all other calls after 1 minute. That is
enough for `Delete`, because the pool repeats it.

Machines usually start from a standard Ubuntu template, and the setup script
does the rest. A new machine is ready for a runner after about 3 minutes. The
setup installs packages, so this depends on their mirror: with a slow one, it
took more than 7 minutes in a test.

The API cannot create a disk template, but an operator can
[make one by hand](disk-templates.md) that already contains Docker and the
image. In tests, installing Docker took 13 to 15 seconds and pulling the image
14 to 18 seconds. Such a template saves the first and most of the second, so an
estimated 25 to 30 seconds. It may be more, because snapd and pollinate do their
slow first start only once for each disk. This was never measured.

### State of a machine

| Krystal   | onejob                                          |
| --------- | ----------------------------------------------- |
| `started` | running                                         |
| `failed`  | stopped                                         |
| `stopped` | stopped, or pending if it may not have booted   |
| others    | pending, such as `allocating` or `transferring` |

A machine that has not booted yet has the state `stopped`, like one that powered
itself off. If the provider reported that, the pool would delete the machine. It
therefore reports a `stopped` machine as pending until it has seen it in another
state, or until the machine is 5 minutes old. The state of the build does not
help, because it can be complete before the machine starts.

The local clock can be wrong. The age is therefore the difference between two
times that Krystal sets: the `Date` header of the answer and the creation time
in the same answer. The local clock only counts if the header is missing or
cannot be read.

An answer can be older than what another call saw meanwhile, so only what was
seen before the request counts. A state that the API does not document is
pending, but does not prove that the machine has booted.

What the provider knows about a machine is only in memory: its name, and whether
it was seen in another state than `stopped`. The state only matters while the
machine is less than 5 minutes old. The name matters until the machine is gone,
because the trash does not show it. A build does not prove that its machine
still belongs to the compute config, because someone can have taken it over.

A successful `List` forgets each machine that it does not return, because that
machine is gone or no longer belongs to the compute config. It only keeps those
that another call has recognized since that `List` began. If someone takes a
machine over and moves it to the trash before the provider has noticed the
change, or while a request about it is on its way, the provider can still count
it as its own. While no `List` succeeds, each machine is remembered for at least
an hour after it was last seen.

The provider remembers the builds that this process requested apart from that,
each for at least an hour. It finds them by the requested name, and by the ID of
the machine once `Create` has read it from the build. They stay if the provider
forgets the machine. After a restart, only the state and the age count.

### Listing machines

The list of the organization has neither the state nor the annotations of a
machine, so each machine needs one more request. To avoid requests for other
machines, the API filters the list by the annotation `onejob`. That annotation
does not prove anything by itself. The answer to the second request has what
decides about the [ownership](#ownership). A machine that is gone by then is
left out.

`List` then adds the machines in the trash as stopped, so that a deletion that
was interrupted by a restart is completed. It reads the trash last, so that a
machine that moves there meanwhile is not missed. A machine that someone
restores from the trash meanwhile can be missing until the next `List`. The API
only shows the ID of a machine in the trash. If the provider knows a machine
with that ID, it reports the machine under the name that it had when it was last
recognized.

For a machine that it does not know, such as after a restart, the provider
requests the list of disks, which still has the host name. It accepts only host
names for which `compute.IsName` confirms the complete format and the compute
config. The prefix `onejob-` is not enough, because the machine that runs onejob
may have it too. All other machines stay in the trash, which Krystal keeps for 3
days. After a restart, only the current host name of a machine in the trash
counts. If someone changed it to one that is not accepted, the provider does not
find the machine, and Krystal removes it later. The creation time of a machine
in the trash is not available, so `List` returns the current time.

If any request fails or an answer lacks something that it must have, `List`
returns an error and no machines. The pool would otherwise forget those that are
missing. If a machine has no group, or a disk no machine, the answer must say so
with null. It is an error if the field is missing. It is also an error if the
annotations of a machine are missing or null, because a machine without any has
an empty list.

A list with more than 100 entries has several pages. If an entry disappears
between two requests, another one can move to a page that was read before. The
provider therefore returns an error if it did not get as many entries as the
first page announced. The next call reads the list again. It does not notice if
one entry is added and another one removed at the same time. The API leaves out
the number of entries if a list is very long, and that is an error too.

### Deleting a machine

Deleting a machine stops it and moves it to the trash, so `Delete` also purges
that one trash object. It never purges the whole trash. Purging also deletes the
disk and releases the IP addresses.

`Delete` begins by asking for the machine, and does so again every 10 seconds
until it is gone. What it does next depends on the answer. It can therefore
continue at every point, also in a new process after its first `List`:

- The machine exists: `Delete` moves it to the trash, but not while it may still
  be building. If the machine does not belong to the compute config, it returns
  an error and deletes nothing. If the machine is still there after its deletion
  was accepted, `Delete` waits 10 seconds before it looks again and repeats the
  deletion.
- The machine is in the trash: `Delete` purges it and waits for the result. It
  first checks that the trash object is the one of this machine. If the provider
  does not know the machine as its own, it returns an error and purges nothing,
  because someone may have taken the machine over.
- The machine is not found: it is deleted.

Deleting a machine that is still being built leaves its disk and an IP address
behind, which may cost money and do not show whose they were. `Delete` therefore
first waits until the provider no longer reports the machine as pending, and
until its build has ended if the provider knows the build. Only the states
`complete` and `failed` mean that a build has ended. The build must also show
that it made this machine. The provider may only know a build by the name of the
machine, and someone can change that to the name of another machine. If the
build shows another machine or none, `Delete` waits as if the build had not
ended. It does not wait for a machine that is more than 5 minutes old, so that a
build that hangs cannot keep the machine forever. If the time for the call runs
out first, `Delete` returns an error, and the pool tries again. This is common
for a machine that has just been created, because it boots for longer than that.
The error therefore wraps `compute.ErrDeleting` if this call has seen a reason
to wait, or if Krystal has accepted a deletion or a purge from it. This also
applies if the time runs out during a request or in the delay after a rate
limit. It does not wrap it if Krystal answered that a request failed, even if
that answer arrives when the time ends. All other errors are real ones from the
start.

The API accepts a purge while the machine is still stopping, but the task then
fails and the machine stays in the trash. This took up to 51 seconds in tests.
`Delete` repeats the purge until it succeeds.

Deleting a running machine took 52 seconds in a test. Deleting one that was
still being built took 107 seconds in two calls, and 140 seconds in three calls
when Krystal needed more than a minute for the purge.

A purge deletes the disk a few seconds before the machine. A new process cannot
recognize the machine during that time. If a purge failed at that point, which
was never seen, it would not find the machine. Krystal would then remove it
after 3 days.

### Network

onejob reaches the machines on their public IPv4 addresses. Each machine also
gets a public IPv6 address, because jobs may need one. The
[security group](#groups) protects both. It covers a new machine from its first
boot and blocks other runner machines too. IPv6 ping is not blocked.

The firewall that each machine loads during boot is a second layer. It does not
protect the machine before it is loaded, and without a security group everything
from the internet would reach the machine until then.

## Adding a provider

These are the interfaces and what implements them. The comments in the code have
the exact rules for each method:

| Kind    | Interface                                            | First implementation                                   |
| ------- | ---------------------------------------------------- | ------------------------------------------------------ |
| Jobs    | [`jobs.Provider`](../internal/jobs/jobs.go)          | GitHub Actions, as runner scale sets                   |
| Compute | [`compute.Provider`](../internal/compute/compute.go) | Virtual machines, from a driver and an access provider |
| Driver  | [`vm.Driver`](../internal/compute/vm/vm.go)          | Krystal Cloud                                          |
| Access  | [`access.Provider`](../internal/access/access.go)    | SSH                                                    |

A **compute provider** creates a machine for a variant and runs the setup script
on it. Its list must include every machine whose creation has returned, with the
name that was requested. The name must come from the service and not from inside
the machine. The list must also include machines whose deletion has not
finished, and those that stopped by themselves, as stopped. A provider can ask
for more time to create a machine than the pool gives to other calls. It should
say if it is certain that a creation failed, because the pool can then use
another target at once.

It must recognize a machine before it sends a credential, and a machine whose
setup failed must stop. It must record the queue on the machine before it starts
the runner, refuse a second start, and make sure that the machine stops when the
runner exits or cannot be started. Checking a machine that has no queue must
make every earlier start fail that is still on its way.

It can support [notes of the setup script](#notes-of-the-setup-script): it sets
`ONEJOB_NOTE` for the script, and returns the note with the check of a machine
that is ready and has no queue. Without that, a jobs provider misses what its
script would tell, and everything else works.

For virtual machines, `internal/compute/vm` meets most of these rules together
with an access provider, so that only a **driver** is needed. The driver must
run cloud-init with the user data that it gets, and must not read or log it. Its
machines must be reachable by the access provider.

An **access provider** supplies the user data that prepares a machine for it and
runs the setup script. The rules for checking and starting above are up to it,
and so are the notes. A **driver** has nothing to do with them.

A **jobs provider** needs a setup script for each runner set, which may be
empty. The script is the same for all machines of the set and contains no
credentials, because the compute service and every job can read it. It should be
small, because services limit the size of user data. The provider also needs a
way to count the jobs of a queue, a runner that exits after one job, and a safe
way to remove a runner that has no job. After a restart, the name of the queue
comes from the machine, where a job could have changed it. The provider must not
trust it, and returns an error if it never served that queue since it started.

If its setup script leaves notes, the jobs provider implements
`jobs.NoteReader`. This does not depend on how it gets its jobs, so a provider
that polls can use it in the same way.

The config can change while onejob runs, without an effect on the jobs that run.
The interfaces have no method for that, because it is up to the daemon and the
provider how new settings are taken over:

- Only one jobs provider can run for each name, so it has to change its settings
  itself. It must still answer for runners of queues that it does not serve
  anymore. The pool asks for the setup script again after each change.
- A compute provider can be replaced by another one. The new one must use the
  same IDs for the machines and understand the handles of the old one, and calls
  of the old one go on next to it. The daemon tells the pool where the machines
  are and what a new machine of each variant is like, as texts that the pool
  only compares.

A compute provider can help the operator in two ways. A check can say why a
machine is not ready, without any text from the machine. The error of a deletion
can say that it only needs more time.

Both kinds of provider can tell more for the [status](#status-and-health), with
an optional interface. Its method returns at once, without a request, and its
texts have no secret and nothing from a machine. What a jobs provider has read
from a note and validated, such as a time, can be in them. This also applies to
the errors of all other methods except for the check of a machine, because the
status shows them:

- `jobs.Reporter` says which queues are connected, since when and why others
  fail, and since when the CI system has not answered at all. Time in which the
  provider has not asked for all queues yet does not count. For a provider that
  polls, connected means that the last poll worked. It also says for each queue
  whether the pool has its demand from the provider. That is not so before the
  first report, and after the provider gave the demand up because the CI system
  did not answer for long. Its other problems are sentences whose names and
  errors come separately, so that the status can cut each on its own. Without
  `jobs.Reporter`, the status has no numbers of queues and takes every demand as
  known, and `/readyz` does not notice that the provider has no connection.
- `compute.Reporter` has problems that no call of the pool shows, such as a
  wrong setting that a check found.

Calls must end when they are told to, because onejob waits for them before it
stops. Settings that only one provider has stay in the configuration of that
provider.

### Containers instead of virtual machines

A machine does not have to be virtual hardware. A provider for Kubernetes could
create a pod for each machine. It would implement the compute provider directly,
without a driver, user data, an address or SSH:

- `Create` creates a pod that waits, and `Check` reports whether it does.
- `Start` hands the script over through the API of Kubernetes. The queue can be
  recorded outside of the pod, such as in an annotation, where a job cannot even
  change it.
- The pod ends with its runner and is not restarted, and `List` then reports it
  as stopped.
- It does not have to support [notes](#notes-of-the-setup-script). If it runs a
  setup script, the note can be a file that `Check` reads through the same API.

The scripts of a jobs provider assume a machine with Docker today. The script of
the GitHub provider starts the image of the runner as a container. A pod would
run that image directly. To support both, a jobs provider could describe the
same runner in two ways later: as a script for a machine with Docker, and as an
image with its command for a compute provider that runs images. There is nothing
for this in the interfaces yet. The pool would not change, because it only
passes the runner on.

## Open questions

- How long does GitHub keep a job that waits for a machine? Half an hour was
  tested. Machines can be busy for up to 12 hours.
