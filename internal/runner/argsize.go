package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"syscall"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
)

// CommandTooBigError is a command the system does not start for its size
// (§5.2 "The prompt's size"): some CLIs take their prompt as one
// command-line argument, and a system bounds what a command may carry.
type CommandTooBigError struct {
	// Size is the longest argument's bytes with its closing zero byte
	// when Limit is set, else the bytes of all arguments and the
	// environment together, each with its zero byte.
	Size int64
	// Limit is the most bytes this system takes for one argument, the
	// zero byte included; 0 when no single argument is over it.
	Limit int64
}

// Error implements error. It names sizes alone, never a piece of the
// command.
func (e *CommandTooBigError) Error() string {
	if e.Limit > 0 {
		return fmt.Sprintf("one argument of its command line takes %s bytes with the closing zero byte, and this system allows %s",
			groupThousands(e.Size), groupThousands(e.Limit))
	}
	return fmt.Sprintf("its arguments and environment take %s bytes together, more than this system allows", groupThousands(e.Size))
}

// PromptTooBigText formats a prompt-too-big failure to start a CLI:
// start begins the text, as "start the worker"; agent names the harness
// and, when not empty, the model; big names the sizes alone, never a
// piece of the prompt.
func PromptTooBigText(start, harness, model string, big *CommandTooBigError) string {
	agent := harness
	if model != "" { // an older engine may name the harness alone
		agent += " (model " + model + ")"
	}
	return fmt.Sprintf("%s: the prompt is too big for %s: %s", start, agent, big)
}

// maxArgBytes is the most bytes this system takes for one argument, its
// closing zero byte included, or 0 when it has no such limit. Linux
// allows 32 pages (MAX_ARG_STRLEN): 131,072 bytes with pages of 4 KiB.
// macOS bounds only the arguments and the environment together, which
// the failed start itself reports (StartError).
func maxArgBytes() int64 {
	if runtime.GOOS == "linux" {
		return 32 * int64(os.Getpagesize())
	}
	return 0
}

// CheckArgs measures a finished command's arguments against this
// system's limit on a single one and returns a *CommandTooBigError for
// the longest argument over it, nil when the command passes or the
// system has no such limit.
func CheckArgs(args []string) error {
	limit := maxArgBytes()
	if limit == 0 {
		return nil
	}
	var longest int64
	for _, a := range args {
		longest = max(longest, int64(len(a))+1)
	}
	if longest > limit {
		return &CommandTooBigError{Size: longest, Limit: limit}
	}
	return nil
}

// StartError sorts a failed start of cmd: the system's refusal for the
// size (E2BIG) becomes a *CommandTooBigError, naming the total when no
// single argument is over the limit; any other error stays as it is.
func StartError(cmd *exec.Cmd, err error) error {
	if !errors.Is(err, syscall.E2BIG) {
		return err
	}
	if big := CheckArgs(cmd.Args); big != nil {
		return big
	}
	var total int64
	for _, list := range [][]string{cmd.Args, cmd.Environ()} {
		for _, s := range list {
			total += int64(len(s)) + 1
		}
	}
	return &CommandTooBigError{Size: total}
}

// finishNotStarted completes a job whose CLI never started. A setting of
// the user's that the adapter refused (adapter.SettingError) is the kind
// adapter.ErrSetting with that error's text alone, which the agent's broken
// reason carries whole: start would only push the variable's name back. A command
// too big for the system is a failure of its own kind,
// engine.ErrorKindPromptTooBig, with the size and the limit beside the
// text: a retry of the same prompt on the same CLI would only meet it
// again. Anything else, a command that could not be built or spawned, is
// the environment's failure, not the agent's: the infra
// kind, retried and charged to no health. start begins the text, as
// "start the worker"; parts, when not empty, names the sizes of the
// prompt's known parts.
func (r *jobRun) finishNotStarted(ctx context.Context, start string, err error, parts string) {
	var setting *adapter.SettingError
	if errors.As(err, &setting) {
		r.deliverError(ctx, api.Completion{Error: setting.Error(), SessionID: r.sessionIDOf(), ErrorKind: string(adapter.ErrSetting)})
		return
	}
	var big *CommandTooBigError
	if !errors.As(err, &big) {
		r.finishWithInfraError(ctx, start+": "+err.Error())
		return
	}
	msg := PromptTooBigText(start, r.grant.Agent, r.grant.AgentModel, big)
	if parts != "" {
		msg += "; " + parts
	}
	r.deliverError(ctx, api.Completion{
		Error:       msg,
		SessionID:   r.sessionIDOf(),
		ErrorKind:   engine.ErrorKindPromptTooBig,
		PromptSize:  big.Size,
		PromptLimit: big.Limit,
	})
}
