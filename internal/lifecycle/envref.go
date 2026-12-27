package lifecycle

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/engine"
)

// Reference schemes of an env.<harness>.<VAR> key (§5.1).
const (
	envRefKeychain = "keychain:"
	envRefFile     = "file:"
)

// envKnownHarnesses are the harnesses an env.<harness>.<VAR> key may name.
var envKnownHarnesses = func() map[string]bool {
	names := adapter.HarnessNames()
	known := make(map[string]bool, len(names))
	for _, name := range names {
		known[name] = true
	}
	return known
}()

var envHarnessList = func() string {
	names := adapter.HarnessNames()
	return strings.Join(names[:len(names)-1], ", ") + " or " + names[len(names)-1]
}()

var envVarName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// setEnvRef records one env.<harness>.<VAR> key. The config holds the
// reference alone, never a value: a value written where a reference
// belongs is refused without being echoed.
func setEnvRef(cfg *FileConfig, key, value string) error {
	rest, _ := strings.CutPrefix(key, "env.")
	harness, name, ok := strings.Cut(rest, ".")
	if !ok || !envKnownHarnesses[harness] || !envVarName.MatchString(name) {
		return fmt.Errorf("want env.<harness>.<VAR> with a harness of %s", envHarnessList)
	}
	if envReserved(name) {
		return fmt.Errorf("%s is set by the runner or the adapter and cannot be configured", name)
	}
	if err := checkSecretRef(value); err != nil {
		return err
	}
	if cfg.Env == nil {
		cfg.Env = map[string]map[string]string{}
	}
	if cfg.Env[harness] == nil {
		cfg.Env[harness] = map[string]string{}
	}
	cfg.Env[harness][name] = value
	return nil
}

// checkSecretRef refuses a config value that is not a reference,
// keychain:<item> or file:<path>. The value is never echoed: it may be a
// secret written where a reference belongs.
func checkSecretRef(value string) error {
	var target string
	switch {
	case strings.HasPrefix(value, envRefKeychain):
		target = strings.TrimPrefix(value, envRefKeychain)
	case strings.HasPrefix(value, envRefFile):
		target = strings.TrimPrefix(value, envRefFile)
	default:
		return fmt.Errorf("want a reference, keychain:<item> or file:<path>; the config never holds a value")
	}
	if target == "" {
		return fmt.Errorf("the reference names nothing")
	}
	return nil
}

// trackerHostKey is the <host> of a tracker.<host>.token key: a DNS name
// or IPv4 address, or a bracketed IPv6 address, with an optional port.
var trackerHostKey = regexp.MustCompile(`^([a-z0-9]([a-z0-9.-]*[a-z0-9])?|\[[0-9a-f:.]+\])(:[0-9]{1,5})?$`)

// setTrackerToken records one tracker.<host>.token key (§12.2): the
// reference to the token the engine reads the forge at host[:port] with,
// the host of a project's tracker_url. Like an env key it holds the
// reference alone, never a value.
func setTrackerToken(cfg *FileConfig, key, value string) error {
	return setTrackerRef(&cfg.TrackerTokens, key, "token", value)
}

// setTrackerWriteToken is setTrackerToken for tracker.<host>.write_token,
// the token the engine writes to the forge with.
func setTrackerWriteToken(cfg *FileConfig, key, value string) error {
	return setTrackerRef(&cfg.TrackerWriteTokens, key, "write_token", value)
}

// setTrackerRoleWriteToken records one tracker.<host>.write_token.<login>
// key: the reference to the token of the forge user <login> on the forge
// at host[:port]. The key is cut at its first ".write_token.", since the
// host holds no '_' and a login may hold '.' and '_'. The host is checked
// as setTrackerRef checks it, the login by the form of a role's
// forge_user, and both are lowercased; the value is a reference, never
// echoed.
func setTrackerRoleWriteToken(cfg *FileConfig, key, value string) error {
	rest, _ := strings.CutPrefix(key, "tracker.")
	host, login, _ := strings.Cut(rest, ".write_token.")
	host = strings.ToLower(host)
	if !trackerHostKey.MatchString(host) {
		return fmt.Errorf("want tracker.<host>.write_token.<login>, the host[:port] of the project's tracker_url, with no scheme, user name or path")
	}
	if !engine.ValidForgeUser(login) {
		return fmt.Errorf("want tracker.<host>.write_token.<login>, a forge login: letters, digits, '.', '_' and '-', starting and ending with a letter or digit, at most 40 characters")
	}
	if err := checkSecretRef(value); err != nil {
		return err
	}
	if cfg.TrackerRoleWriteTokens == nil {
		cfg.TrackerRoleWriteTokens = map[string]map[string]string{}
	}
	if cfg.TrackerRoleWriteTokens[host] == nil {
		cfg.TrackerRoleWriteTokens[host] = map[string]string{}
	}
	cfg.TrackerRoleWriteTokens[host][strings.ToLower(login)] = value
	return nil
}

// setTrackerRef records the reference of one tracker.<host>.<name> key
// under its host in refs.
func setTrackerRef(refs *map[string]string, key, name, value string) error {
	rest, _ := strings.CutPrefix(key, "tracker.")
	host, ok := strings.CutSuffix(rest, "."+name)
	host = strings.ToLower(host)
	if !ok || !trackerHostKey.MatchString(host) {
		return fmt.Errorf("want tracker.<host>.%s, the host[:port] of the project's tracker_url, with no scheme, user name or path", name)
	}
	if err := checkSecretRef(value); err != nil {
		return err
	}
	if *refs == nil {
		*refs = map[string]string{}
	}
	(*refs)[host] = value
	return nil
}

// ResolveTrackerToken resolves the tracker.<host>.token reference of the
// forge at host (host[:port], any case) into its token. ok is false when
// the config names no reference for the host. A failure names the key and
// the reference, never a value. A nil run uses the real `security`
// program. The caller hands the token to the forge request alone.
func ResolveTrackerToken(refs map[string]string, host string, run SecretCommand) (token string, ok bool, err error) {
	return resolveTrackerRef(refs, host, "token", run)
}

// ResolveTrackerWriteToken is ResolveTrackerToken for the
// tracker.<host>.write_token reference.
func ResolveTrackerWriteToken(refs map[string]string, host string, run SecretCommand) (token string, ok bool, err error) {
	return resolveTrackerRef(refs, host, "write_token", run)
}

// ResolveTrackerRoleWriteToken is ResolveTrackerToken for the
// tracker.<host>.write_token.<login> reference of the forge user login
// (any case) on the forge at host. A failure names that key and the
// reference, never a value.
func ResolveTrackerRoleWriteToken(refs map[string]map[string]string, host, login string, run SecretCommand) (token string, ok bool, err error) {
	host, login = strings.ToLower(host), strings.ToLower(login)
	ref, ok := refs[host][login]
	if !ok {
		return "", false, nil
	}
	if run == nil {
		run = runSecretCommand
	}
	token, err = resolveEnvRef(ref, run)
	if err != nil {
		return "", true, fmt.Errorf("tracker.%s.write_token.%s = %s: %w", host, login, ref, err)
	}
	return token, true, nil
}

func resolveTrackerRef(refs map[string]string, host, name string, run SecretCommand) (token string, ok bool, err error) {
	host = strings.ToLower(host)
	ref, ok := refs[host]
	if !ok {
		return "", false, nil
	}
	if run == nil {
		run = runSecretCommand
	}
	token, err = resolveEnvRef(ref, run)
	if err != nil {
		return "", true, fmt.Errorf("tracker.%s.%s = %s: %w", host, name, ref, err)
	}
	return token, true, nil
}

// envIsolationVars are the variables the isolation of a repository job
// stands on (a repository job runs on what brigada gives it and the user's
// sign-in, and loads no personal plugin, hook, instruction, memory file or
// user settings file; a claude job on macOS without a sign-in token is
// the exception, since its Keychain sign-in is keyed to the configuration
// directory: it keeps the user's own, and the names stay reserved there
// too). The adapters set a CLI's own
// home and config variables — CLAUDE_CONFIG_DIR, CODEX_HOME and the rest — to a directory
// of the job's, and a configured value rides last: the runner applies the
// env.<harness>.<VAR> entries after the adapter built the command
// (internal/runner/jobrun.go, runWorker), so a configured one would
// silently undo the isolation. The same holds for the opencode switches
// OPENCODE_DISABLE_CLAUDE_CODE, OPENCODE_DISABLE_CLAUDE_CODE_SKILLS and
// OPENCODE_DISABLE_CLAUDE_CODE_PROMPT, which the adapter sets so a job
// loads none of the user's ~/.claude compatibility files: a configured
// value would turn that loading back on. OPENCODE_CONFIG is reserved for
// its own reason: no adapter sets it, but the CLI merges the file it names
// whole into the config it loads — its plugins, hooks and instructions
// included, where brigada's rules never go — so a configured value would
// hand a job a settings file whole. HOME and the XDG names no adapter
// sets; they are reserved because a CLI resolves its own directories from
// them, and a configured value there would defeat the isolation the same
// way or move the user's own directories under a job.
// OPENCODE_CONFIG_CONTENT, the other config variable, stays the user's to
// set: the adapter merges a configured value under its own rules rather
// than taking it whole. The isolation has no opt-out key.
var envIsolationVars = []string{
	"HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME",
	"CLAUDE_CONFIG_DIR", "OPENCODE_CONFIG_DIR", "QWEN_CONFIG_DIR", "QWEN_CLI_HOME",
	"KIMI_CODE_HOME", "CODEX_HOME",
	"OPENCODE_DISABLE_CLAUDE_CODE", "OPENCODE_DISABLE_CLAUDE_CODE_SKILLS",
	"OPENCODE_DISABLE_CLAUDE_CODE_PROMPT", "OPENCODE_CONFIG",
}

// envReserved names the variables the runner and the adapters pin: the
// worktree's PWD, brigada's own variables, the permission and telemetry
// pins of the sandboxed harnesses, and the isolation variables of
// envIsolationVars — for opencode four of them, the
// OPENCODE_DISABLE_CLAUDE_CODE switches because the adapter sets them to
// keep the user's ~/.claude compatibility files out of a job and a
// configured value would load them again, and OPENCODE_CONFIG because the
// CLI merges the file it names whole into its config, where brigada's
// rules never go. OPENCODE_PERMISSION stays reserved though opencode v2
// never reads it — an older CLI may, and a user value there would widen
// its scope. OPENCODE_CONFIG_CONTENT is not reserved: it may carry a
// user's provider config, and the opencode adapter merges a configured
// value under its own rules (adapter.HarnessEnvMerger).
func envReserved(name string) bool {
	switch name {
	case "PWD", "DSH_PERMISSION_MODE", "DSH_TELEMETRY_MODE", "OPENCODE_PERMISSION", "OPENCODE_DISABLE_PROJECT_CONFIG", "OPENCODE_CONFIG_PROJECT_DISABLE":
		return true
	}
	return strings.HasPrefix(name, "BRIGADA_") || slices.Contains(envIsolationVars, name)
}

// SecretCommand runs a program and returns its standard output. It is the
// seam a test replaces; nil means the real program.
type SecretCommand func(name string, args ...string) ([]byte, error)

func runSecretCommand(name string, args ...string) ([]byte, error) {
	var out bytes.Buffer
	cmd := exec.Command(name, args...)
	cmd.Stdout = &out
	// Stderr is dropped: nothing the helper prints belongs in an error.
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// ResolveHarnessEnv resolves the env.<harness>.<VAR> references of the
// config for the named harnesses into "VAR=value" entries per harness. A
// failure names the key and the reference, never a value. A nil run uses
// the real `security` program.
func ResolveHarnessEnv(refs map[string]map[string]string, harnesses []string, run SecretCommand) (map[string][]string, error) {
	if run == nil {
		run = runSecretCommand
	}
	out := map[string][]string{}
	for i, h := range harnesses {
		if slices.Contains(harnesses[:i], h) {
			continue
		}
		names := make([]string, 0, len(refs[h]))
		for name := range refs[h] {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			ref := refs[h][name]
			value, err := resolveEnvRef(ref, run)
			if err != nil {
				return nil, fmt.Errorf("env.%s.%s = %s: %w", h, name, ref, err)
			}
			out[h] = append(out[h], name+"="+value)
		}
	}
	return out, nil
}

func resolveEnvRef(ref string, run SecretCommand) (string, error) {
	var raw string
	switch {
	case strings.HasPrefix(ref, envRefFile):
		path := strings.TrimPrefix(ref, envRefFile)
		info, err := os.Stat(path)
		if err != nil {
			return "", fmt.Errorf("cannot read the file: %s", pathErrReason(err))
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("the file is not a regular file")
		}
		if info.Mode().Perm() != 0o600 {
			return "", fmt.Errorf("the file has mode %04o; it must be mode 0600 (chmod 600)", info.Mode().Perm())
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("cannot read the file: %s", pathErrReason(err))
		}
		raw = string(data)
	case strings.HasPrefix(ref, envRefKeychain):
		item := strings.TrimPrefix(ref, envRefKeychain)
		data, err := run("security", "find-generic-password", "-w", "-s", item)
		if err != nil {
			return "", fmt.Errorf("the keychain (macOS `security`) has no readable item %q on %s", item, runtime.GOOS)
		}
		raw = string(data)
	default:
		return "", fmt.Errorf("unknown reference scheme")
	}
	value := strings.TrimRight(raw, "\r\n")
	if value == "" {
		return "", fmt.Errorf("the reference resolves to an empty value")
	}
	return value, nil
}

// pathErrReason is an os error's cause without the path.
func pathErrReason(err error) string {
	if pe, ok := err.(*os.PathError); ok {
		return pe.Err.Error()
	}
	return "unreadable"
}
