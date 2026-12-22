package main

import (
	"bufio"
	"flag"
	"io"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
)

// initFlow holds the state runInit's phases share: the flags and their
// values, the writers, arguments and single stdin reader, the repository
// and runtime the opening phases settle, and the choices and the plan the
// later phases make.
type initFlow struct {
	fs     *flag.FlagSet
	flags  initFlags
	args   []string
	stdout io.Writer
	stderr io.Writer
	reader *bufio.Reader

	// askedHarness names every harness whose worker questions this run
	// asks; an interactive answer replaces every saved line of an asked
	// harness, while a run that does not ask keeps lines per pair.
	askedHarness     map[string]bool
	parallelProvided bool
	baseProvided     bool
	toolsProvided    bool
	parallelAnswered bool

	canAsk   bool
	terminal bool
	styled   bool

	// the repository, its registration and the runtime, as the opening
	// phases settle them
	root           string
	origin         string
	canon          string
	selectedRemote string
	configPath     string
	cores          int

	sources map[string]initModelSource
	probes  map[string]harnessProbe
	shown   map[string]bool

	saved             map[string][]agentSpec
	savedAny          map[string][]agentSpec
	defaultForeman    agentSpec
	projectForeman    agentSpec
	projectHasForeman bool
	rerun             bool
	requireFamily     bool
	foremanWant       agentSpec
	foremanHasEffort  bool
	foremanSpec       agentSpec
	foremanEffort     string
	foremanPicked     bool

	usable    []agentSpec
	chosen    *agentSpec
	families  map[string]bool
	isLimited bool

	keptAgents    []string
	keptSpecs     []agentSpec
	adverts       []api.Agent
	runnerAgents  []agentSpec
	runnerAdverts []api.Agent

	capValues map[string]string
	capNotes  []string
	branch    branchPlan

	// the plan: the project.yaml on disk and the one proposed, and the
	// files the plan writes
	projectFile   string
	projectOld    []byte
	projectExists bool
	projectCheck  string
	proposed      []byte
	proposedCfg   engine.ProjectConfig
	generated     []wireFile
	wiring        []wireFile
	files         []wireFile

	// what apply did, for the final summary
	engineRunning bool
	capsChanged   bool
	written       int
	result        lifecycle.RunnerStartResult
	restarted     bool
}
