package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// readProjectConfig reads the project.yaml that exists, if any: it must
// name this repository, and the check command it records is the check
// menu's current entry.
func (f *initFlow) readProjectConfig() int {
	file := filepath.Join(f.root, filepath.FromSlash(engine.ProjectConfigPath))
	if err := initSafeFile(file); err != nil {
		return fail(f.stderr, err)
	}
	old, err := os.ReadFile(file)
	exists := err == nil
	if err != nil && !os.IsNotExist(err) {
		return fail(f.stderr, err)
	}
	projectCheck := ""
	if exists {
		cfg, err := engine.ParseProjectConfig(old)
		if err != nil {
			return fail(f.stderr, err)
		}
		if cfg.Repo != f.canon {
			return fail(f.stderr, fmt.Errorf("project.yaml names another repository; correct it before init"))
		}
		_ = json.Unmarshal(cfg.Values[engine.SettingDefaultCheck], &projectCheck)
	}
	f.projectFile = file
	f.projectOld = old
	f.projectExists = exists
	f.projectCheck = projectCheck
	return 0
}

// selectCheck settles the default check command: --check's, the check
// menu's choice in an interactive run, else the menu's default.
func (f *initFlow) selectCheck() int {
	check := f.flags.check
	checkProvided := *check != ""
	if *check == "none" || *check == "-" {
		*check = ""
	}
	if !checkProvided {
		candidates, err := checkCandidates(f.root)
		if err != nil {
			return fail(f.stderr, err)
		}
		entries := initCheckEntries(candidates, f.projectCheck, f.projectExists)
		if f.canAsk {
			command, exhausted, err := askInitCheck(f.stdout, f.ask, entries, candidates)
			if err != nil {
				return fail(f.stderr, err)
			}
			if exhausted {
				return usagef(f.stderr, "--check: no usable answer; type a command or - for no check, or pass --check COMMAND")
			}
			*check = command
		} else {
			*check = entries[initCheckDefault(entries)].Command
		}
	}
	return 0
}

// proposeConfig builds the project.yaml init plans to write: the defaults
// for this repository and check command, naming the role files and skills
// the plan generates (§5.9, §5.10).
func (f *initFlow) proposeConfig() int {
	proposed, err := engine.ProjectConfigDefaults(f.projectOld, f.canon, *f.flags.check, *f.flags.tools)
	if err != nil {
		return fail(f.stderr, err)
	}
	// A project whose default role files already exist on disk is not new:
	// init gives it no instructions_base, so a full copy is never put on a
	// base that would duplicate the default (§5.9).
	if roleFilesOnDisk(f.root) {
		proposed, err = engine.ProjectConfigGuidance(proposed)
	} else {
		proposed, err = engine.ProjectConfigGuidanceBase(proposed, *f.flags.base)
	}
	if err != nil {
		return fail(f.stderr, err)
	}
	proposedCfg, err := engine.ParseProjectConfig(proposed)
	if err != nil {
		return fail(f.stderr, err)
	}
	f.proposed = proposed
	f.proposedCfg = proposedCfg
	return 0
}
