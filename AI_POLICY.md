# AI Contribution Policy

This fork is developed with the help of AI coding assistants, and contributions made with them are welcome.
What matters is not which tools you used, but that a person stands behind the result.

This policy replaces the upstream one, which does not accept AI-generated contributions.
If you also send a change to [siderolabs/omni-infra-provider-proxmox](https://github.com/siderolabs/omni-infra-provider-proxmox), follow the policy in that repository.

## How this project uses AI

Much of the code, tests and documentation in this fork was written with an AI coding agent and reviewed by the maintainer.
Commits made that way carry a `Co-Authored-By` trailer naming the assistant, and the pull request links the session it came from.
Every change still goes through the same checks: unit tests with the race detector, static analysis and the container build, and, for larger behaviour changes, end-to-end tests against a real Proxmox cluster and Omni.

## What we ask of contributors

- **A person is responsible.** Open issues and pull requests from your own account. You must understand the change, be able to explain it and answer review yourself, with or without help from tools.
- **Verify it.** Run the tests, and for behaviour changes describe how you checked them against Proxmox and Omni. Do not report bugs or submit fixes for problems you have not reproduced.
- **Say when AI did most of the work.** A short note or a `Co-Authored-By` trailer is enough. It helps review and is never a reason on its own to reject a contribution.
- **Keep it focused.** Large, unrelated or unreviewed generated changes are hard to review and may be closed with a request to split them.

## Automated agents

Agents may open pull requests when a person asked for the work and is accountable for it, as the maintainer does in this repository.
Unattended bots, spam and pull requests nobody will answer for are closed, and repeated abuse is blocked.
Dependency update bots configured by the maintainer (such as Renovate) are allowed.

## Licensing

By contributing, you confirm that you have the right to submit the work under the [Mozilla Public License 2.0](LICENSE).
Do not submit generated code that reproduces code under an incompatible license.
