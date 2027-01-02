# Disk templates

This page describes how to make a disk template that already has Docker and the
image of the runner. New machines start faster with it. You do not need one:
onejob works with the standard Ubuntu template, which is what
[Setup](setup.md#ids-and-permalinks) uses.

A disk template is only a cache. Every new machine still runs its whole setup:
it pulls the image and copies and checks the runner. Docker then only loads what
has changed since the template was made. An old template, or one without an
expected part, makes the start slower, but not wrong.

With the default image, a template saves an estimated 25 to 30 seconds of about
3 minutes, and possibly more. Nobody has measured it.

## Make a template

You need a shell as root on a new virtual machine, and the config of onejob.

1. Create a virtual machine at Krystal from the standard Ubuntu 24.04 template,
   with a key, or with a password that you use nowhere else. Do not use a
   machine that onejob created, and none that does something else: the last step
   makes it unusable. Put only on it what
   [all jobs may see](#what-must-not-be-on-the-machine).
2. Print the script where onejob runs. The names are those of a jobs provider
   and of one of its runner sets in the config:

   ```sh
   bin/onejob template-script --config ~/.config/onejob/onejob.yaml \
     --jobs personal --runner-set linux > template.sh
   ```

   This sends no request. The script has the name of the image, but no
   credentials and nothing else from the config.

3. Copy the script to the new machine, and nothing else. Never copy the config
   or a key of onejob there:

   ```sh
   scp template.sh root@ADDRESS:/run/
   ```

4. Optional: log in to the machine, install Docker, and pull
   [images that jobs use often](#images-for-jobs).
5. Log in to the machine and run the script, with the host name of that machine
   in place of `HOSTNAME`. Read the name from its prompt and type it, because it
   keeps you from running the script on the wrong computer. Do not let a command
   fill it in:

   ```sh
   bash /run/template.sh HOSTNAME
   ```

   At the end, nobody can log in to the machine anymore, and it powers off. If
   it still runs a few minutes after you lost the connection, delete it and
   begin again.

6. Do not start the machine again. In the web console of Krystal, take a
   snapshot of its disk and make a disk template from that. The
   [guide of Krystal](https://docs.katapult.io/docs/product/storage/disks/templates/quickstart)
   has the steps.
7. Look up the permalink of the new template, with the command for
   `disk_templates` in [Setup](setup.md#ids-and-permalinks).
8. [Try the template](#try-it), and then delete the machine.

If several runner sets use the template, print the script for the one whose jobs
have to start fastest. The others work too, but pull what their image does not
share with the one in the template.

## Try it

Try the template with a variant and a runner set of their own, so that other
jobs do not depend on it yet:

```yaml
compute:
  london:
    krystal:
      variants:
        templated:
          package: example-small
          disk_template: PERMALINK
jobs:
  personal:
    runner_sets:
      linux-templated:
        targets:
          - { compute: london, variant: templated }
```

Add these to what the config has,
[apply the change](operations.md#apply-a-change) and run a job with
`runs-on: linux-templated`. In the log of onejob, compare the time between
`created machine` and `machine is idle` with that of a machine from the standard
template. If the job runs, put the permalink into the `disk_template` of the
variants that shall use it.

If the machine does not become ready, look at
[A machine is never ready](operations.md#a-machine-is-never-ready). To go back,
put the old permalink into `disk_template` and apply that. Jobs that run go on,
and idle machines are replaced.

## What the script does

It first checks the machine, and changes nothing if one of these is not true:

- Its only argument is the host name of the machine, and it runs as root.
- The machine is virtual, has Ubuntu 24.04 and cloud-init, and cloud-init is not
  turned off.
- onejob never used the machine, and does not run on it.

Then it runs the same setup as every new machine: it installs Docker, pulls the
image and checks the runner. If that fails, you can still log in, solve the
problem and run the script again.

At the end it removes what must not be the same on every machine, and powers
off:

- The directories `.ssh` and `.docker` of all users, all passwords and the host
  keys of SSH.
- The machine ID, the random seed, and the state and logs of cloud-init, so that
  a new machine is set up as one.
- All files in `/var/log`, and the network settings that cloud-init made.
- The files of the runner, because every machine copies them from its image
  again. Docker keeps the image.

## What must not be on the machine

Every job on a machine from the template has root there, and can read the whole
disk. The script only removes the logins above. Deleting a file does not help
either, because a snapshot can still have its content, and a job can search the
disk for it. Do not put these on the machine:

- credentials, such as in a file or in a command that the history of the shell
  keeps. `/run` is only in memory, so a file there is not on the disk,
- private code or images that not every repository with access to the runners
  may see, and
- other programs that start by themselves. They would run next to every job.

A disk from which onejob already started a machine cannot become a template.
That machine may have run a job, and the job can have left anything. onejob
refuses every new machine with such a disk, and its log says
[why](operations.md#a-machine-is-never-ready). Make the template from a new
machine.

## Images for jobs

Jobs start with an empty cache of Docker, apart from the image of the runner.
Images that many jobs use can be in the template too. Install Docker and pull
them before you run the script, for example:

```sh
apt-get update
apt-get install -y --no-install-recommends docker.io
docker pull postgres:17.5
```

If you have to log in to a registry for that, run this before `docker login` and
in the same shell, so that the credentials stay in memory:

```sh
export DOCKER_CONFIG=/run/docker-login
```

`docker run` uses an image that is there, even if its tag means a newer one by
now, and `docker build` can do so too. A digest never changes, and the tag of an
exact version rarely does. For other tags, let the jobs pull the image, such as
with `docker run --pull always`. That is still fast, because Docker only loads
what has changed.

It is not known whether a machine starts slower from a larger template, so only
add what many jobs use.

## When to make a new one

A template never has to be renewed for jobs to run. Make a new one if

- machines start slower again, because the image has changed so much that little
  of the old one is left, or
- you want newer packages. A machine only installs Docker if it has none, and
  onejob turns off the daily upgrades. Docker and the system therefore stay as
  they are in the template.

Begin with a new machine from the standard template each time.

## What is not known

Krystal does not document the following, and onejob was not tested with it:

- whether cloud-init works with a template of your own as it does with the
  standard one. If it does not, machines never become ready. This is the reason
  to [try it](#try-it) first.
- whether the machine has to be off for a snapshot. The script powers it off in
  any case.
- which version of a template a new machine gets if there are several. A new
  template for each change avoids the question.
- whether a template of a large disk fits a package with a smaller one. Make it
  on the smallest package that shall use it.
- what snapshots and templates cost.
