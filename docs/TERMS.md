# Terms of use

brigada coordinates AI coding CLIs that you already have. These are the rules it is built around, in plain words. They describe how brigada is meant to be used and what its code does; they are not legal advice.

## The rules

1. **Official CLIs only.** brigada drives the command-line tools the vendors publish (Claude Code, Codex, Kimi, opencode, and the experimental dsh and qwen-code adapters for DeepSeek's and Alibaba's CLIs; dsh always sends the code it reads to DeepSeek). It does not call a vendor's private endpoints, and it does not talk to a model provider on its own.
2. **Unmodified.** The CLIs run as installed. brigada does not patch them, wrap their network traffic or change their login flow. It starts them as processes and reads their output. What they may do is the permission brigada passes through per agent as `permission=`, for a review as for a work job, beside brigada's own flags and settings and the values you configure explicitly; a headless job loads none of your personal settings or rules (except claude on macOS, which still loads your claude settings, plugins, hooks and instructions, because the Keychain sign-in is keyed to the configuration directory), while an attached chat keeps your own harness configuration. For a work or review job brigada contributes no tool allowlist or sandbox mode of its own; the foreman's tool scope is one brigada sets per harness (qwen-code's has no read-only scope). Codex foreman MCP calls are approved by a model (`approvals_reviewer=auto_review`), not by a person. The scope per harness is in [GUIDE section 8](guide/08-agents.md#scope-per-harness).
3. **Your own accounts.** Each CLI is signed in by you, through the vendor's own sign-in, with an account that is yours. brigada never asks for, copies or stores your passwords, tokens or keys.
4. **Your configured accounts, one login each.** brigada uses the accounts you have configured, one login per account, and does not create or add logins of its own. When one account is rate-limited, brigada cools it and dispatches the work to another configured account, or waits.
5. **No credential pooling.** One person's logins are not shared with other people. Do not run a brigada runner for people who are not you on your accounts.
6. **No reselling.** Do not offer access to your subscriptions, or to brigada driving them, to anyone else.
7. **No telemetry, no hosted service.** brigada sends no usage data and runs no service of its own. Its store, transcripts and outcome record stay in your state directory. Some things do leave your machine, and all are yours to decide on:
   - The official CLIs send your prompts and the code they read to their model provider, as they do when you use them by hand.
   - The runner pushes task branches, landed commits and sync merges on the land target, and the waiting ref `refs/brigada/land/<target>` of a landing held at the push gate to the git remote of your repo. It also deletes brigada's own task branches and waiting refs there once they are no longer needed.
   - When a release is requested (`brigada release request`), the runner pushes the release's merge commit to a `brigada/release/<id>` branch of that remote and, after green CI and as `gate_release` allows, to the default branch. It deletes release branches it no longer needs.
   - With `plan_files` on, as it is by default, the engine pushes plan files to the `brigada/plans` branch of that remote, or the branch `plan_file_branch` names. They hold the task graph: titles, task states, dependencies and open questions, with the repository's URL, task names, branches, issue numbers, commit lines, extra repositories and the other task settings; no specs or transcripts.
   - `brigada init` and `brigada doctor` push a scratch commit to `refs/brigada/probe/<hex>` on the git remote of your repo, to check that you can push. It carries your git `user.name` and `user.email` and the files of your current `HEAD` commit without its history, so committed work you have not pushed goes with it. The ref is deleted right after; if that fails, it stays and the command prints how to remove it.
   - brigada's commands, engine and runner also fetch, clone and look up branches: on the git remote of your repo and the repositories `extra_repos` names. A fetch or a look-up sends no content of yours.
   - An agent's `issue_read` tool asks GitHub, through your `gh` login, for an issue or pull request of the project's repository.
   - With `tracker: gitea`, brigada reads issues and pull requests of your project's repository from your Gitea-compatible server (`tracker_url`). It sends the repository's owner and name and the number, with the token `tracker.<host>.token` when you set one.
   - The same issue reads, from GitHub or that server, are also made to check the issues a task names under `require_issue` and the issues a release request names.
   - For a release of a project with `tracker: gitea`, the engine asks that server for the CI status of the release commit, with the token `tracker.<host>.token` when you set one.
   - When you set `notify.webhook`, notifications go to the webhook URL you configured: the project, the kind, one line of text, the task and plan numbers and the time.

   This list is what brigada's own code sends. The commands you configure (the check, setup, `land_ready`, `after_land` and `after_release`) and what your agents run can reach the network on their own.

## API-key fallback

If a vendor's terms do not allow what you want to do with a subscription login, the fallback is to use that vendor's API with your own key instead.

brigada has no API-key mode of its own. The adapters start each CLI with your environment (minus brigada's own variables and your git-forge, cloud and registry credentials; the vendors' own `ANTHROPIC_*` and `OPENAI_*` variables stay) and leave its authentication alone, so a CLI that you have configured for API-key use, the way its vendor documents, is driven just the same, except through a cloud provider: the scrub strips the Bedrock, Vertex and Azure credentials (such as `AWS_SECRET_ACCESS_KEY`, `AWS_BEARER_TOKEN_BEDROCK`, `GOOGLE_APPLICATION_CREDENTIALS` and every `AZURE_*` variable). The config file's `env.<harness>.<VAR>` key, set to `keychain:<item>` or `file:<path>`, passes one variable, such as an API key or one of those credentials, to that harness's jobs and the chats you attach on it only ([GUIDE section 13](GUIDE.md#13-configuration-reference)). The dsh adapter takes `DEEPSEEK_API_KEY` from your environment (or dsh's own credential store), and opencode reads its provider keys from your environment or its own store; both pass through the same way. A dedicated per-adapter API-key mode is not built. API use is billed by the vendor under its own terms, separately from any subscription.

## Vendor terms

Each vendor has its own terms for its CLI, its subscriptions and automated or headless use. **You are responsible for following the terms of every vendor whose CLI you connect to brigada.** Those terms change; reread them before you rely on them, and again when they are updated. Start from the vendor's current legal and usage-policy pages for the product you use (for example, the legal pages of Claude Code, Codex, Kimi and opencode, and of the model providers you sign in to through opencode). opencode can route to third-party model providers, and their terms are yours to check as well.

The maintainers' position: driving the official, unmodified CLIs with the user's own logins, one person per account, is the use brigada is designed for, and the rules above are meant to keep it there. That is a statement of intent and design, not a claim that any vendor has approved it, and it does not replace reading the vendor's current terms. If a vendor's terms do not permit your use, do not use that vendor with brigada.

## No warranty

brigada is licensed under the Apache-2.0 license (see [LICENSE](../LICENSE)). Its workers run in git worktrees, not containers, each under its CLI's own permission scope ([GUIDE section 8](guide/08-agents.md#scope-per-harness)). They inherit your environment minus the credential scrub, so a check command, a test run or a kimi worker can still reach your remaining credentials and the network. Do not point brigada at a repository you do not trust, and review what it changes before you merge it.
