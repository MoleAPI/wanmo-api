---
name: wanmo-release
description: Select Wanmo branches, review upstream updates, and promote tested frontend or API commits.
---

Run from the product checkout. Confirm the owner and the working tree with `git remote -v` and `git status -sb`. The frontend is MoleAPI/wanmo (source unorouter/unorouter), and the gateway is MoleAPI/wanmo-api (source unorouter/new-api).

| Ref | Role | How it advances |
| --- | --- | --- |
| origin/upstream | Exact upstream main commit | Maintainer fetches the official source, verifies the SHA and fast-forwards the mirror without tags. |
| origin/dev | Default integration and testing branch | Open a same-repository pull request from a short-lived feature, fix or upstream-review branch based on dev. Set the PR base explicitly in a fork. |
| origin/main | Production release source | Promote dev through a pull request to main after recording the tested SHA, test results, release authorization and rollback revision. A Git ref alone does not establish the deployed version. |

On a fresh clone add a remote named upstream for the source above. Configure `git config remote.pushDefault origin` and a disabled upstream push URL (`git remote set-url --push upstream https://invalid.invalid/read-only`). Fetch without tags. Check `git merge-base --is-ancestor origin/upstream upstream/main` before `git push origin refs/remotes/upstream/main:refs/heads/upstream`. Investigate a rewritten source history instead of force-pushing. A maintainer updates the mirror. Do local development from origin/dev.

For upstream intake, review the pinned source SHA and diff on a topic branch. Review inherited Actions workflows, schedules, image destinations and k8s changes as part of every intake. The fork's dev branch omits upstream publication workflows. Preserve license and attribution.

For testing, record the exact dev SHA and environment, exercise the changed entry points, and use isolated credentials and data. Before promotion, fetch again and confirm dev still points to the tested revision, the PR has no untested changes, and its resulting tree matches that revision. Keep merge ancestry when promoting. For an urgent correction, isolate the change, run the same test and promotion path; if dev contains unrelated unreleased work, stop and agree on the release scope. After any authorized deployment verify the running version and retain the previous verified artifact. Roll back to that artifact or use a revert PR without rewriting shared history.
