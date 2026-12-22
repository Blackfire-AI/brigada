package engine

import (
	"errors"
	"fmt"
	"strings"
)

// TaskClass is one row of the closed table of task classes (§6.1 "Task
// classes", GUIDE §7): what the class means and every rule that reads
// it. The list is closed: no tool and no setting adds a class or changes
// what one does; a new class is a row here, a code change reviewed like
// any other.
type TaskClass struct {
	// Name is the class as a task stores it.
	Name string
	// Meaning is the one-line meaning the refusal text quotes.
	Meaning string
	// Lands: a done, approved task of the class is landed (§7.1), and a
	// dependent's landing waits for its landing.
	Lands bool
	// Reviewed: a done run gets a code review (§7) before the task is
	// done.
	Reviewed bool
	// FixRounds: a failed check queues a fix round (§3); without them
	// the task parks at needs_foreman.
	FixRounds bool
	// DefaultApproved: the class is in the default approval_classes
	// (§6.3).
	DefaultApproved bool
	// SoloSkipsPlanReview: a plan of exactly one task of the class skips
	// the plan review (§6.2).
	SoloSkipsPlanReview bool
}

// The class names. classImplement is also the class an empty class
// means.
const (
	classImplement = "implement"
	classReview    = "review"
	classAnswer    = "answer"
)

// taskClasses is the table, in the order the refusal text lists it.
var taskClasses = []TaskClass{
	{
		Name: classImplement, Meaning: "changes the repository",
		Lands: true, Reviewed: true, FixRounds: true, DefaultApproved: true,
	},
	{
		Name: classReview, Meaning: "reads a branch and reports",
		DefaultApproved: true, SoloSkipsPlanReview: true,
	},
	{
		Name: classAnswer, Meaning: "investigates or answers a question, no change to keep",
		DefaultApproved: true,
	},
}

// TaskClasses returns a copy of the class table, in its order.
func TaskClasses() []TaskClass {
	return append([]TaskClass(nil), taskClasses...)
}

// ErrInvalidClass marks a write naming a class outside the table; its
// text is ClassRefusal's.
var ErrInvalidClass = errors.New("invalid task class")

// ClassRefusal is the one refusal text for a class outside the table:
// it names the bad class and the three valid classes, each with its
// one-line meaning.
func ClassRefusal(name string) string {
	valid := make([]string, len(taskClasses))
	for i, c := range taskClasses {
		valid[i] = fmt.Sprintf("%s (%s)", c.Name, c.Meaning)
	}
	return fmt.Sprintf("class %q is not a task class: the classes are %s", name, strings.Join(valid, ", "))
}

// classError carries ClassRefusal's text and matches ErrInvalidClass.
type classError struct{ name string }

func (e classError) Error() string        { return ClassRefusal(e.name) }
func (e classError) Is(target error) bool { return target == ErrInvalidClass }

// ValidateClass checks a class a write is about to store against the
// table: "" (which means implement) and every table name pass; any
// other name is refused with ClassRefusal's text, wrapping
// ErrInvalidClass.
func ValidateClass(name string) error {
	if name == "" {
		return nil
	}
	if _, ok := lookupClass(name); ok {
		return nil
	}
	return classError{name: name}
}

func lookupClass(name string) (TaskClass, bool) {
	for _, c := range taskClasses {
		if c.Name == name {
			return c, true
		}
	}
	return TaskClass{}, false
}

// classOrDefault is the class name as stored: "" means implement.
func classOrDefault(name string) string {
	if name == "" {
		return classImplement
	}
	return name
}

// classOf is the row execution reads for a class name: "" reads
// implement's row, and a stored name outside the table — data written
// before the list closed — reads answer's (§6.3 "Stored classes"): it
// never lands, gets no code review and no fix rounds and holds no
// dependent. The plan gate does not read it: it judges the name as
// stored.
func classOf(name string) TaskClass {
	if c, ok := lookupClass(classOrDefault(name)); ok {
		return c
	}
	c, _ := lookupClass(classAnswer)
	return c
}

// defaultApprovedClasses lists the table's classes that are in the
// default approval_classes, in table order.
func defaultApprovedClasses() []string {
	var out []string
	for _, c := range taskClasses {
		if c.DefaultApproved {
			out = append(out, c.Name)
		}
	}
	return out
}

// landingClassesSQL is the SQL list of the classes that land, for a
// query's `class IN (...)`: the names are the table's own constants, so
// quoting them inline is safe.
func landingClassesSQL() string {
	var out []string
	for _, c := range taskClasses {
		if c.Lands {
			out = append(out, "'"+c.Name+"'")
		}
	}
	return strings.Join(out, ", ")
}
