package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

func (f *initFlow) askRemote(remotes []gitRemote) (string, error) {
	fmt.Fprintln(f.stdout, "Choose the repository's remote:")
	for _, r := range remotes {
		shown := "(no URL)"
		if len(r.urls) > 0 {
			shown = engine.RedactRepoURL(r.urls[0])
		}
		fmt.Fprintf(f.stdout, "  %s  %s\n", r.name, shown)
	}
	fmt.Fprint(f.stdout, "Remote name (--remote NAME): ")
	answer, err := f.reader.ReadString('\n')
	if err != nil && err != io.EOF {
		return "", err
	}
	return strings.TrimSpace(answer), nil
}

func (f *initFlow) askLine(prompt, flags string) (string, error) {
	if !f.canAsk {
		return "", nil
	}
	if !f.terminal {
		prompt = strings.TrimRight(prompt, " \t")
	}
	prompt = initPrompt(f.stdout, prompt)
	if f.terminal {
		fmt.Fprint(f.stdout, prompt)
	} else {
		fmt.Fprintln(f.stdout, strings.TrimRight(prompt, " \t"))
	}
	v, err := f.reader.ReadString('\n')
	if err == io.EOF && len(v) == 0 {
		return "", fmt.Errorf("no input available; supply %s; use --agent for accounts and --signed-in for authentication", flags)
	}
	if err != nil && err != io.EOF {
		return "", fmt.Errorf("cannot read answer (%v); supply %s; use --agent for accounts and --signed-in for authentication", err, flags)
	}
	return strings.TrimSuffix(strings.TrimSuffix(v, "\n"), "\r"), nil
}

func (f *initFlow) ask(prompt, flags string) (string, error) {
	v, err := f.askLine(prompt, flags)
	return strings.TrimSpace(v), err
}

func (f *initFlow) confirm(prompt, flags string) (bool, error) {
	v, err := f.ask(prompt+" [y/N] ", flags)
	v = strings.ToLower(v)
	return v == "y" || v == "yes", err
}

func (f *initFlow) confirmedCLI(h string) bool {
	return f.probes[h].signedIn || f.flags.signedIn[h]
}

func (f *initFlow) authenticate(spec agentSpec, defaultYes ...bool) (bool, error) {
	h := spec.harness
	confirmed := f.probes[h].signedIn || f.flags.signedIn[h]
	if f.canAsk && !f.shown[h] {
		f.shown[h] = true
		status := f.probes[h].status
		if f.flags.signedIn[h] && !f.probes[h].signedIn {
			status = "signed in"
		}
		switch {
		case f.styled:
			fmt.Fprintln(f.stdout)
			initCLIStatus(f.stdout, h, f.probes[h], confirmed)
		case !confirmed && h == "kimi":
			fmt.Fprint(f.stdout, "\n  kimi: init can't check sign-in. If you're not signed in, run `kimi login`\n  first, or leave kimi out.\n")
		case !confirmed && h == "opencode" && !f.probes[h].checked:
			fmt.Fprint(f.stdout, "\n  opencode: init can't check sign-in. If you're not signed in, run\n  `opencode auth login` first, or leave opencode out.\n")
		default:
			fmt.Fprintln(f.stdout)
			printInitWrapped(f.stdout, "  ", "  ", initHarnessLabel(h)+": "+status)
		}
		if h == "dsh" {
			printInitDshKeyNote(f.stdout)
		}
	}
	if confirmed {
		return true, nil
	}
	name := h
	if spec.accountLabel() != h {
		name += " account " + spec.accountLabel()
	}
	if h == "kimi" || h == "opencode" || h == "dsh" || h == "qwen-code" {
		// A rerun that used this CLI keeps using it on Enter.
		if len(defaultYes) > 0 && defaultYes[0] {
			v, err := f.ask("    Use "+name+"? [Y/n]: ", "--signed-in "+h)
			return !strings.EqualFold(v, "n") && !strings.EqualFold(v, "no"), err
		}
		v, err := f.ask("    Use "+name+"? [y/N]: ", "--signed-in "+h)
		return strings.EqualFold(v, "y") || strings.EqualFold(v, "yes"), err
	}
	return f.confirm("    Are you signed in to "+name+"?", "--signed-in "+h)
}
