package main

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// selectParallel is step 3, tasks at once on this machine: an interactive
// run may type a number in place of the default loadRuntime settled.
func (f *initFlow) selectParallel() int {
	flags := &f.flags
	if f.canAsk {
		fmt.Fprintln(f.stdout)
		initStep(f.stdout, 3, "tasks at once", "")
		var defaults []string
		for _, h := range initHarnesses {
			if f.probes[h].installed {
				defaults = append(defaults, fmt.Sprintf("%s %d", h, initAccountDefaults[h]))
			}
		}
		printInitWrapped(f.stdout, "  ", "  ", initDim(f.stdout,
			fmt.Sprintf("Each running task is one agent CLI working in its own copy of the repo, plus your check command, so this is bounded by your machine. This one has %d cores. Each CLI's account also gets its own limit (%s, brigada's defaults, never above this number); change any of them later with brigada config.", f.cores, strings.Join(defaults, ", "))), 74)
		if !f.parallelProvided {
			for attempt := 0; attempt < 3; attempt++ {
				answer, err := f.ask(fmt.Sprintf("    Tasks at once [%d]: ", *flags.parallel), "--parallel N")
				if err != nil {
					return fail(f.stderr, err)
				}
				if answer == "" {
					break
				}
				n, err := strconv.Atoi(answer)
				if err == nil && n >= 1 && n <= 64 {
					*flags.parallel = n
					f.parallelAnswered = true
					break
				}
				if attempt == 2 {
					return usagef(f.stderr, "--parallel N: want an integer from 1 to 64")
				}
				fmt.Fprintln(f.stdout, "    enter an integer from 1 to 64; try again.")
			}
		}
	}
	return 0
}

// planCaps sets the caps init saves and the plan reports: tasks at once,
// the plan's cap and each chosen account's, none above tasks at once.
func (f *initFlow) planCaps(rt *runtime) {
	flags := &f.flags
	capValues := map[string]string{
		"caps.global": strconv.Itoa(*flags.parallel), "caps.plan": "3",
	}
	for _, spec := range f.usable {
		key := "caps.account." + spec.accountLabel()
		n := min(initAccountDefaults[spec.harness], *flags.parallel)
		if previous, ok := capValues[key]; ok {
			old, _ := strconv.Atoi(previous)
			n = min(n, old)
		}
		capValues[key] = strconv.Itoa(n)
	}
	// A cap the config file already names keeps its value: init adds only
	// missing keys, so a rerun or a second repository never resets a cap
	// the user tuned. An explicit tasks-at-once answer (--parallel or a
	// typed number) replaces caps.global; --overwrite-config replaces
	// every existing cap. The plan reports each kept and each changed
	// value.
	var capNotes []string
	for _, key := range slices.Sorted(maps.Keys(capValues)) {
		old, ok := initExistingCap(rt.file.Caps, key)
		if !ok || strconv.Itoa(old) == capValues[key] {
			continue
		}
		if *flags.overwrite || (key == "caps.global" && (f.parallelProvided || f.parallelAnswered)) {
			capNotes = append(capNotes, fmt.Sprintf("%s changes from %d to %s", key, old, capValues[key]))
			continue
		}
		capNotes = append(capNotes, fmt.Sprintf("%s stays %d; this run would set %s (--overwrite-config replaces it)", key, old, capValues[key]))
		capValues[key] = strconv.Itoa(old)
	}
	f.capValues = capValues
	f.capNotes = capNotes
}
