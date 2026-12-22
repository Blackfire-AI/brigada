package main

// TestInitFlagPhaseRefusals pins the exit-code families and check order of
// init's extracted flag phases: argument errors before the defer exit 2,
// refusals after it exit 1 with the usage hint still printed.

import "testing"

func TestInitFlagPhaseRefusals(t *testing.T) {
	for _, tc := range []initDiffCase{
		{
			name:     "positional argument",
			args:     []string{"extra"},
			wantCode: 2,
			wantErr:  "brigada: init takes no positional arguments; run it inside one repository\nRun 'brigada init --help' for usage.\n",
		},
		{
			name:     "positional before take-default",
			args:     []string{"--take-default", "worker", "extra"},
			wantCode: 2,
			wantErr:  "brigada: init takes no positional arguments; run it inside one repository\nRun 'brigada init --help' for usage.\n",
		},
		{
			name:     "base invalid",
			args:     []string{"--base", "bogus"},
			wantCode: 2,
			wantErr:  "brigada: --base: want default or none\nRun 'brigada init --help' for usage.\n",
		},
		{
			name:     "base before parallel",
			args:     []string{"--base", "bogus", "--parallel", "0"},
			wantCode: 2,
			wantErr:  "brigada: --base: want default or none\nRun 'brigada init --help' for usage.\n",
		},
		{
			name:     "signed-in unknown harness",
			args:     []string{"--signed-in", "bogus"},
			wantCode: 2,
			wantErr:  "brigada: invalid value \"bogus\" for flag -signed-in: unknown harness \"bogus\"\nRun 'brigada init --help' for usage.\n",
		},
		{
			name:     "parallel too small",
			args:     []string{"--parallel", "0"},
			wantCode: 1,
			wantErr:  "brigada: --parallel N: want an integer from 1 to 64\nRun 'brigada init --help' for usage.\n",
		},
		{
			name:     "parallel too large",
			args:     []string{"--parallel", "65"},
			wantCode: 1,
			wantErr:  "brigada: --parallel N: want an integer from 1 to 64\nRun 'brigada init --help' for usage.\n",
		},
		{
			name:     "parallel before yes and probe",
			args:     []string{"--parallel", "0", "--yes", "--probe"},
			wantCode: 1,
			wantErr:  "brigada: --parallel N: want an integer from 1 to 64\nRun 'brigada init --help' for usage.\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkInitDiff(t, tc)
		})
	}
}

func TestInitShortHelpMatchesHelp(t *testing.T) {
	longCode, longOut, longErr := runInitDiff("--help")
	shortCode, shortOut, shortErr := runInitDiff("-h")
	if shortCode != longCode || shortOut != longOut || shortErr != longErr {
		t.Errorf("runInit(-h) = (%d, %q, %q), want same as --help (%d, %q, %q)",
			shortCode, shortOut, shortErr, longCode, longOut, longErr)
	}
}
