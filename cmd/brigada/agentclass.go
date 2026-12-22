package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// unknownClassError is agentSpecs.Set's refusal of a line whose only fault
// is a class outside the engine's table (a bad-class line): every other part
// of it parsed, so spec still says which agent it registers. A line with any
// other fault gets that fault's error instead, and readers of the agents file
// keep treating it as a line of a newer format.
type unknownClassError struct {
	line  string
	class string
	spec  agentSpec
}

func (e *unknownClassError) Error() string {
	return fmt.Sprintf("--agent %q: %s", e.line, engine.ClassRefusal(e.class))
}

// pair is the harness/model agents remove takes for the line.
func (e *unknownClassError) pair() string { return agentPair(e.spec) }

// badClassLines returns the saved lines whose only fault is an unknown class,
// and whether any other line registers an agent.
func badClassLines(lines []string) (bad []*unknownClassError, good bool) {
	for _, line := range lines {
		var one agentSpecs
		err := one.Set(line)
		var unknown *unknownClassError
		switch {
		case errors.As(err, &unknown):
			bad = append(bad, unknown)
		case err == nil:
			good = true
		}
	}
	return bad, good
}

// checkBadClassLines refuses saved lines holding a bad-class line, naming
// each with the command that removes it. With no good line left, agents add
// has nothing to build on once they are gone, so it names init too.
func checkBadClassLines(lines []string) error {
	bad, good := badClassLines(lines)
	if len(bad) == 0 {
		return nil
	}
	parts := make([]string, len(bad))
	for i, e := range bad {
		parts[i] = fmt.Sprintf("line %q: %s; remove it with brigada agents remove %s", e.line, engine.ClassRefusal(e.class), e.pair())
	}
	msg := "saved agents: " + strings.Join(parts, "; ")
	if !good {
		msg += "; to set agents again, run brigada init --overwrite-config"
	}
	return errors.New(msg)
}

// badClassFlag is how agents list and config show a bad-class line. good says
// whether any line of the file still registers an agent.
func badClassFlag(e *unknownClassError, good bool) string {
	remedy := "remove it with brigada agents remove " + e.pair()
	if !good {
		remedy += ", then set agents again with brigada init --overwrite-config"
	}
	return fmt.Sprintf("%s (unknown class %s: the runner will not start; %s)", e.line, e.class, remedy)
}

// initAgentFlag is init's --agent. It takes a spec with an unknown class so
// that init's own check of the agents refuses it, as a setup refusal (exit 1,
// "agent classes:") rather than a malformed flag.
type initAgentFlag struct{ agents *agentSpecs }

func (f *initAgentFlag) String() string {
	if f == nil || f.agents == nil {
		return ""
	}
	return f.agents.String()
}

func (f *initAgentFlag) Set(v string) error {
	err := f.agents.Set(v)
	var unknown *unknownClassError
	if errors.As(err, &unknown) {
		f.agents.specs = append(f.agents.specs, unknown.spec)
		return nil
	}
	return err
}
