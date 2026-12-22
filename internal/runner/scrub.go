package runner

import (
	"os"
	"strings"
)

// credentialEnvNames are the ambient variables that carry the user's own
// credentials to the services their tools reach — git forges, cloud
// providers, package registries, an ssh agent. The runner holds them
// because the user's shell did; none of them belongs to a worker, a
// setup command or a check, which run code the task or the repository
// chose (§5.8). The vendors' own model logins are not in this list: a
// worker CLI runs on them, so the worker's scrub keeps them. They have
// a list of their own, signinEnvPrefixes, and only the setup command
// and the two checks lose them (Config.markedCommandEnv).
var credentialEnvNames = map[string]bool{
	// git and its forges
	"GH_TOKEN": true, "GITHUB_TOKEN": true, "GH_ENTERPRISE_TOKEN": true, "GITHUB_ENTERPRISE_TOKEN": true,
	"GITLAB_TOKEN": true, "GITLAB_PRIVATE_TOKEN": true, "GL_TOKEN": true, "CI_JOB_TOKEN": true,
	"BITBUCKET_TOKEN": true, "BITBUCKET_APP_PASSWORD": true,
	"GITEA_TOKEN": true, "GITEA_ACCESS_TOKEN": true, "FORGEJO_TOKEN": true, "TEA_TOKEN": true,
	"GIT_ASKPASS": true, "SSH_ASKPASS": true, "SSH_AUTH_SOCK": true,
	"GIT_SSH": true, "GIT_SSH_COMMAND": true, "GIT_CONFIG_COUNT": true,
	// cloud providers
	"AWS_ACCESS_KEY_ID": true, "AWS_SECRET_ACCESS_KEY": true, "AWS_SESSION_TOKEN": true,
	"AWS_SECURITY_TOKEN": true, "AWS_PROFILE": true, "AWS_SHARED_CREDENTIALS_FILE": true,
	"AWS_WEB_IDENTITY_TOKEN_FILE": true, "AWS_CONTAINER_AUTHORIZATION_TOKEN": true,
	"AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE": true, "AWS_BEARER_TOKEN_BEDROCK": true,
	"GOOGLE_APPLICATION_CREDENTIALS": true, "GOOGLE_CREDENTIALS": true, "GOOGLE_OAUTH_ACCESS_TOKEN": true,
	"CLOUDSDK_AUTH_ACCESS_TOKEN": true, "CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE": true,
	"DIGITALOCEAN_ACCESS_TOKEN": true, "HCLOUD_TOKEN": true, "CLOUDFLARE_API_TOKEN": true,
	"CF_API_TOKEN": true, "FLY_API_TOKEN": true, "VERCEL_TOKEN": true, "NETLIFY_AUTH_TOKEN": true,
	"HEROKU_API_KEY": true, "KUBECONFIG": true, "VAULT_TOKEN": true, "OP_SERVICE_ACCOUNT_TOKEN": true,
	// package registries and container registries
	"NPM_TOKEN": true, "NODE_AUTH_TOKEN": true, "PYPI_TOKEN": true, "TWINE_PASSWORD": true,
	"CARGO_REGISTRY_TOKEN": true, "GEM_HOST_API_KEY": true, "DOCKER_AUTH_CONFIG": true,
}

// credentialEnvPrefixes cover families of variables: a git config
// injected through the environment (it can carry an auth header), and
// the providers whose every variable is a login.
var credentialEnvPrefixes = []string{
	"GIT_CONFIG_KEY_", "GIT_CONFIG_VALUE_", "AZURE_", "ARM_CLIENT_", "CARGO_REGISTRIES_",
}

// isCredentialEnv reports whether name is an ambient credential variable.
func isCredentialEnv(name string) bool {
	if credentialEnvNames[name] {
		return true
	}
	for _, p := range credentialEnvPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// signinEnvPrefixes are the families of variables an agent CLI signs in
// with: a vendor key, an OAuth token, an account. A worker keeps them —
// they are how the CLI runs at all — and the setup command and the
// worker and land checks lose them (Config.markedCommandEnv): they run
// code the task or the repository chose, which has no more claim on the
// user's model sign-in than on the user's forge token (§5.8). A
// repository job runs on what brigada gives it and the user's sign-in,
// and nothing else personal is the repository's to read (§5.8). The list
// names families, not the adapters that run on them: a family's variable
// is a sign-in whoever runs the job.
var signinEnvPrefixes = []string{
	"ANTHROPIC_", "CLAUDE_CODE_", "OPENAI_", "OPENCODE_", "DASHSCOPE_",
	"QWEN_", "KIMI_", "MOONSHOT_", "DEEPSEEK_",
}

// isSigninEnv reports whether name is an ambient model sign-in variable.
func isSigninEnv(name string) bool {
	for _, p := range signinEnvPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// brigadaEnvPrefix is the namespace of brigada's own variables; the
// runner's process may hold some (a token, a socket path), and a command
// the repository chose has no business reading them.
const brigadaEnvPrefix = "BRIGADA_"

// JobStateDirVar is the mark of the job guard (§5.8): the absolute path
// of the shared state directory, set in the environment of a job's
// harness, setup command and checks. The name is defined here once.
const JobStateDirVar = "BRIGADA_JOB_STATE_DIR"

// JobConfigVar is the second mark of the job guard (§5.8): the absolute
// path of the config file the runner resolved, named by --config or the
// default, whether or not it exists. It is set and dropped exactly as
// JobStateDirVar is.
const JobConfigVar = "BRIGADA_JOB_CONFIG"

// scrubWorkerEnv is env — nil meaning the process's — without the runner's
// git credentials (gitEnv, §5.1) and without the ambient credentials of
// credentialEnvNames: what a worker CLI is started with (§5.8). The
// model sign-ins (signinEnvPrefixes) stay in it: they are how the agent
// CLI runs. The adapters already drop the brigada-prefixed variables
// themselves.
func scrubWorkerEnv(env, gitEnv []string) []string {
	return dropEnv(env, gitEnv, false)
}

// scrubCommandEnv is scrubWorkerEnv's env for a command the repository
// chose — a setup command or a check — which also loses every
// brigada-prefixed variable. The extra checkouts' BRIGADA_REPO_<NAME>
// and the cache directory are added back by the caller after the scrub.
// It is the base of both command environments; the model sign-ins leave
// it only on markedCommandEnv's path.
func scrubCommandEnv(env, gitEnv []string) []string {
	return dropEnv(env, gitEnv, true)
}

func dropEnv(env, gitEnv []string, brigada bool) []string {
	if env == nil {
		env = os.Environ()
	}
	drop := make(map[string]bool, len(gitEnv))
	for _, kv := range gitEnv {
		if k, _, ok := strings.Cut(kv, "="); ok && k != "" {
			drop[k] = true
		}
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if ok && (drop[k] || isCredentialEnv(k) || brigada && strings.HasPrefix(k, brigadaEnvPrefix)) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// commandEnv is the environment of the commands the user configures
// around a landing — land_ready, after_land and after_release — and the
// base of markedCommandEnv's: the process's, scrubbed as
// scrubCommandEnv says, then the job's own variables given (the extra
// checkouts' paths, the cache directory). It sets no job-guard mark:
// the user configures those commands, which may deploy brigada itself,
// and it keeps the model sign-ins as it always did.
func (c *Config) commandEnv(extra ...string) []string {
	return append(scrubCommandEnv(nil, c.GitEnv), extra...)
}

// markedCommandEnv is commandEnv's for the code the task or the
// repository chose — a setup command, the worker check and the land
// check — in two ways (§5.8): without the model sign-ins
// (signinEnvPrefixes), and with the job guard's mark. The mark is the
// runner's own value, it replaces an inherited one and the names appear
// once; a Config without JobStateDir or JobConfig sets no such mark.
// The sign-ins leave unconditionally: no key opts a job back in.
func (c *Config) markedCommandEnv(extra ...string) []string {
	return c.withJobMark(withoutSigninEnv(c.commandEnv(extra...)))
}

// withoutSigninEnv returns env without the model sign-in variables
// (isSigninEnv), in their order otherwise.
func withoutSigninEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if k, _, ok := strings.Cut(kv, "="); ok && isSigninEnv(k) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// withJobMark returns env without any JobStateDirVar or JobConfigVar
// entry and then, for each of JobStateDir and JobConfig the Config has,
// with the runner's own.
func (c *Config) withJobMark(env []string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); k != JobStateDirVar && k != JobConfigVar {
			out = append(out, kv)
		}
	}
	if c.JobStateDir != "" {
		out = append(out, JobStateDirVar+"="+c.JobStateDir)
	}
	if c.JobConfig != "" {
		out = append(out, JobConfigVar+"="+c.JobConfig)
	}
	return out
}
