# Releasing

[release-please](https://github.com/googleapis/release-please) keeps a pull
request open with the next version and its changelog. Merging it makes a
release:

1. Check the version and the changelog in the pull request
   `chore(main): release X.Y.Z`, and merge it.
2. The workflow `release-please` makes the tag and a draft of the release, and
   then calls the workflow `release`.
3. That one builds the programs from the commit of the tag, tries them on Linux
   and macOS, on amd64 and arm64, attests them and adds them to the draft. It
   publishes the release only if GitHub then has exactly the files that it
   built. Otherwise the release stays a draft, which only people who can write
   to the repository see.

The version comes from the titles of the merged pull requests, which the
workflow `semantic-pr` checks. Before 1.0.0, `feat:` and breaking changes, such
as `feat!:`, raise the middle number, and `fix:`, `perf:` and `revert:` the last
one. Other types, such as `docs:` and `ci:`, make no release.

release-please also reads the descriptions, which become part of the commit.
Before you merge a pull request of somebody else, look for lines that start with
`BREAKING CHANGE:` or `Release-As:`, and for paragraphs that start like a title,
such as `feat: ...`. They change the version or the changelog too.

Each pull request also builds the programs and tries them on the same systems,
with the same workflow. To build them on your own computer, run
`mise run release:snapshot`, which writes them to `dist/` and publishes nothing.

## When a release fails

The tag exists before the programs are built, and nothing may move it, because
`go install` already uses it. Find the job that failed:

- **`build`, `test` or `publish`:** run the failed jobs again within seven days,
  which is how long GitHub keeps the files of the build. After that, or once you
  repaired a mistake in a script or a workflow on `main`, start the workflow by
  hand. It is safe to repeat:

  ```sh
  gh workflow run release.yml -f tag=vX.Y.Z
  ```

  The build uses `.goreleaser.yaml` and the code of the tag. If the mistake is
  there, delete the draft but not the tag, and release the next version.
  Attestations name the commit of the workflow, which is newer than the tag
  then.

- **`release-please`, without a draft:** run that job again.
- **`release-please`, with a draft:** the merged pull request may still have the
  label `autorelease: pending`. Replace it with `autorelease: tagged`, or the
  next run makes a second draft. Then start the workflow by hand if it did not
  run.

A published release is immutable. GitHub refuses to change its files or its tag,
and nobody can use the tag again, even after the release is deleted. If it has a
mistake, release a new version. A draft is not immutable, so all repairs above
work.

## Settings of the repository

These settings are needed:

- **The release bot**, which is a GitHub App, is installed on the repository. It
  can write contents, issues and pull requests. Checks would not run for a pull
  request that the token of a workflow made, and `main` requires one.
- **The environment `release-please`** has the variable `RELEASE_BOT_CLIENT_ID`
  and the secret `RELEASE_BOT_PRIVATE_KEY`. Only the branch `main` can use it. A
  secret of the whole repository would be open to workflows on every branch. If
  the environment is missing, GitHub creates it without that limit, so add the
  limit before the secret.
- **Only squash merging is allowed**, and it uses the title and the description
  of the pull request for the commit. By default, GitHub takes the title of the
  commit if there is only one, which `semantic-pr` does not check.
- **The ruleset of `main`** requires the check `semantic-pr`. Otherwise a commit
  whose title is wrong can be missing from the changelog.
- **Immutable releases** are turned on, so that nobody can change the files or
  the tag of a published release.
