package adapter

// HarnessNames returns the production harness names: the ones an agent's
// harness= value and an env.<harness>.<VAR> key name, and the ones init
// offers. fake is absent because it is the scripted test adapter, which the
// runner alone builds. The order is stable because init lists the harnesses
// in it and a message is formatted from it. A new harness is added here,
// and the guard tests of this issue then fail, naming every place that does
// not know it yet.
func HarnessNames() []string {
	return []string{"claude", "codex", "kimi", "opencode", "dsh", "qwen-code"}
}
