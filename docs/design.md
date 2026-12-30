# Design

This describes the intended design. Nothing but the provider interfaces is
implemented yet, and they may change once the first providers use them.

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
- The **pool** decides how many machines exist and which queue gets one. It
  contains nothing specific to a CI system or compute service.

## Life of a machine

1. The pool creates a machine, with cloud-init user data that only sets up SSH.
2. Once SSH is ready, the machine is idle. The CI system does not know about it,
   so it can still serve any queue.
3. The pool gives the machine to a queue, and asks the jobs provider for a
   runner. It sends the script of the runner over SSH.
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
machines. The queue that has waited longest gets the next machine.

## Rules

- **Never more than `max` machines.** Only the pool creates and deletes
  machines, and it makes those decisions one at a time. Machines count until
  they are deleted, including those that are still being built.
- **Never reuse a machine.** One that was given to a queue is only ever deleted,
  even if its runner did not start.
- **Never leak a machine.** At startup and at a regular interval, the pool lists
  the machines of the compute provider, and deletes those that are stopped or
  older than the maximum lifetime.
- **Never interrupt a job by restarting.** A machine records locally that it was
  given a runner. After a restart, the pool checks this over SSH: a machine with
  a runner is left to finish, and one without is idle. Until the check succeeds,
  the machine counts towards `max` but gets no job.
- **Never delete what onejob did not create.** Compute providers only list
  machines of their own installation, such as those in a dedicated group.
- **Keep credentials off the machines.** They never get the API token of the
  compute service or the key of the GitHub App, only a runner credential that is
  valid for one job.

The compute service is the source of truth for which machines exist, so there is
no database. The SSH key must survive a restart.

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

GitHub does not know that scale sets share machines. If one machine is free, it
may assign a job to several repositories. The extra jobs wait, and GitHub
requeues those that wait too long. Reporting the current capacity in each poll
makes this less likely, but a poll can last about 50 seconds.

## Krystal Cloud provider

Uses [go-katapult](https://github.com/krystal/go-katapult).

- Machines belong to a dedicated virtual machine group, which is how `List`
  recognizes them.
- Deleting a machine moves it to the trash, so `Delete` also purges that one
  trash object. It never purges the whole trash.
- API tokens cannot be limited to a group, so onejob should have its own Krystal
  organization.

## Adding a provider

A compute provider must be able to run cloud-init and be reachable over SSH. A
jobs provider needs a way to count the jobs of a queue, and a runner that exits
after one job. Settings that only one provider has stay in the configuration of
that provider.

## Open questions

- What does GitHub do with a job after it was requeued three times? To be tested
  with two repositories and `max` set to 1.
- Are the IP addresses of a Krystal machine released when it is purged?
- How long does it take from creating a machine until its runner takes a job?
- Which tools go into the disk template, and how is it kept up to date? GitHub
  stops giving jobs to runners more than 63 days behind a new version.
