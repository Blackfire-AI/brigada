package history

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// The engine writes every event as one struct, eventPayload in
// internal/engine, and this package reads the rows back into its own
// structs, tied to it by JSON names alone. A reader built by hand in a
// test keeps passing after the engine renames or retypes a field, and the
// stored rows then word or print as unreadable. The PayloadContract tests
// read both sides from their source — the readers from this package's
// non-test files, the engine's struct from its — and fail on every reader
// name the engine lacks or whose engine type would not decode into the
// reader's. They decode no payload and change no production file.

// payloadContractReaders is every reader of an event payload in this
// package's non-test files, by the name its source gives it: a named type
// by its type, an anonymous struct by the function that declares it. The
// names beside a reader are the ones the engine no longer writes: only
// stored rows from before the role layer's removal (the company roles)
// carry them, and the readers keep them to render those rows. The list is
// exact: the test fails on a name here the reader does not have, and on
// an engine field that carries one again, until the name leaves the list.
// Every other name of a reader is a field of eventPayload whose type
// decodes into the reader's. A reader of live names only is here with none.
var payloadContractReaders = map[string][]string{
	// Live names only. EventRow reads task_landed and task_pushed rows;
	// pickedPayload, job_agent_picked rows; readableText, the question,
	// the findings and the park link of the events that carry them;
	// summaryOf, the key=value line of every other kind.
	"EventRow":      nil,
	"pickedPayload": nil,
	"readableText":  nil,
	"summaryOf":     nil,

	// plan_approved and plan_rejected rows a requester role decided
	// (by, request); role_schedule_message, role_scheduled and
	// role_schedule_delivered rows (entry, due_at, missed,
	// schedule_message).
	"wordsPayload": {"by", "request", "entry", "due_at", "missed", "schedule_message"},
	// role_message rows: the role_messages row, its conversation, its
	// kind, the message a reply answers, a request's ask and deadline, and
	// a foreman reply's standing note.
	"roleMessageSummary": {"kind", "conversation", "message", "reply_to", "ask", "deadline", "still_owed"},
	// role_record_refused rows: the store's words of the refusal, and a
	// refusal before the turn started.
	"roleRecordSummary": {"detail", "refused_at_prepare"},
	// role_reply_failed rows: the message the reply answered.
	"roleReplyFailedSummary": {"to_message"},
	// role_message_dismissed rows: the role_messages row, its kind and
	// who dismissed it.
	"roleDismissedSummary": {"message", "kind", "by"},
	// role_request_withdrawn rows: the recipient, the role_messages row,
	// its kind and the message that settled the request.
	"roleWithdrawnSummary": {"to", "message", "kind", "answered_in"},
	// role_conversation_capped and role_request_overdue rows: the
	// conversation, the message, a request's ask and deadline.
	"roleLimitSummary": {"conversation", "message", "ask", "deadline"},
	// role_message_out_failed, role_delivery_request and
	// role_delivery_update rows (message, conversation, ask, deadline,
	// title, change, accepted_by, plan_tasks); role_message_out_failed and
	// role_message_dropped rows (adapter); role_message_dropped rows
	// (identity, to); role_budget_spent rows (budget); and the handback of
	// the role_budget_spent, role_limited, role_wake_stalled,
	// role_definition_unreadable, role_conversation_capped and
	// role_request_overdue rows.
	"roleEventText": {"message", "conversation", "ask", "deadline", "title", "change", "accepted_by", "plan_tasks",
		"adapter", "identity", "to", "budget", "handback"},
	// role_issue_write_started, role_issue_written and
	// role_issue_write_failed rows: the write tool, the issue, the page of
	// the write, the labels changed, left or of an unknown outcome, the
	// unknown state, the machine key and the forge user. The engine's
	// History read also sets outcome_not_recorded on a started row whose
	// outcome is not recorded, a row it no longer writes.
	"roleIssueSummary": {"tool", "issue", "url", "labels_added", "labels_removed", "labels_not_added",
		"labels_not_removed", "outcome_not_recorded", "outcome_unknown", "state_unknown", "write_key", "forge_user"},
}

// payloadContractLeftOut is the json.Unmarshal of the non-test files that
// decodes no event payload, by reader name and why. It is left out of the
// contract: the engine writes what it reads by another struct.
var payloadContractLeftOut = map[string]string{
	"workerResultText": "readable.go decodes a worker_result message's content into it, not an event payload",
}

// payloadContractRenamed is pickedPayload as it reads today with one field
// renamed: the engine has no agnet, so the contract reports that name.
type payloadContractRenamed struct {
	Agent         int64   `json:"agnet"`
	Score         float64 `json:"score"`
	Pick          string  `json:"pick"`
	Weight        *int    `json:"weight"`
	Draw          float64 `json:"draw"`
	TierAsked     string  `json:"tier_asked"`
	TierServed    string  `json:"tier_served"`
	Placement     string  `json:"placement"`
	FamilyPolicy  string  `json:"family_policy"`
	Fallback      string  `json:"fallback"`
	Pin           int64   `json:"pin"`
	Session       bool    `json:"session"`
	ExcludeAgents []int64 `json:"exclude_agents"`
	Removed       []struct {
		Agent  int64  `json:"agent"`
		Reason string `json:"reason"`
	} `json:"removed"`
}

// payloadContractRetyped is pickedPayload as it reads today with one field
// retyped: the engine's agent is a number, which decodes into no string.
type payloadContractRetyped struct {
	Agent         string  `json:"agent"`
	Score         float64 `json:"score"`
	Pick          string  `json:"pick"`
	Weight        *int    `json:"weight"`
	Draw          float64 `json:"draw"`
	TierAsked     string  `json:"tier_asked"`
	TierServed    string  `json:"tier_served"`
	Placement     string  `json:"placement"`
	FamilyPolicy  string  `json:"family_policy"`
	Fallback      string  `json:"fallback"`
	Pin           int64   `json:"pin"`
	Session       bool    `json:"session"`
	ExcludeAgents []int64 `json:"exclude_agents"`
	Removed       []struct {
		Agent  int64  `json:"agent"`
		Reason string `json:"reason"`
	} `json:"removed"`
}

// TestPayloadContractReadersRegistered fails on a json.Unmarshal of the
// package's non-test files that is neither a registered reader nor left
// out, on a registered reader or historical name that no source has, and
// on an engine field that carries a historical name again.
func TestPayloadContractReadersRegistered(t *testing.T) {
	c := contractNew(t)
	src := c.source(".")
	readers := contractReadersOf(t, src)

	seen := map[string]bool{}
	for _, r := range readers {
		_, known := payloadContractReaders[r.name]
		_, out := payloadContractLeftOut[r.name]
		switch {
		case known && out:
			t.Errorf("%s is both a reader and left out", r.name)
		case !known && !out:
			t.Errorf("%s: json.Unmarshal(%s) is a reader neither in payloadContractReaders nor in payloadContractLeftOut",
				r.sites[0].pos, r.sites[0].arg)
		}
		seen[r.name] = true
	}
	for name := range payloadContractReaders {
		if !seen[name] {
			t.Errorf("payloadContractReaders names %s, which no json.Unmarshal of the package decodes into", name)
		}
	}
	for name := range payloadContractLeftOut {
		if !seen[name] {
			t.Errorf("payloadContractLeftOut names %s, which no json.Unmarshal of the package decodes into", name)
		}
	}

	// The historical names are the reader's own fields, and the engine
	// has none of them again.
	engine := c.engine()
	for _, r := range readers {
		old := payloadContractReaders[r.name]
		if len(old) == 0 {
			continue
		}
		typ := c.readerType(src, r)
		for _, name := range old {
			if typ.field(name) == nil {
				t.Errorf("payloadContractReaders gives %s the historical name %s, which the reader does not have", r.name, name)
			}
			if f := engine.field(name); f != nil {
				t.Errorf("eventPayload carries %s again (%s): %s reads it live, so drop it from payloadContractReaders", name, f.typ.name, r.name)
			}
		}
	}
}

// TestPayloadContractReadersDecode fails on every live reader name the
// engine's eventPayload lacks or whose type would not decode into the
// reader's. It changes no decode: an unreadable payload words and prints
// as before.
func TestPayloadContractReadersDecode(t *testing.T) {
	c := contractNew(t)
	engine := c.engine()
	src := c.source(".")

	consumed := map[string]bool{}
	for _, r := range contractReadersOf(t, src) {
		if _, out := payloadContractLeftOut[r.name]; out {
			continue
		}
		// The historical names are not compared: stored rows carry them,
		// the engine does not write them.
		typ := c.readerType(src, r)
		live := &contractType{name: typ.name, kind: typ.kind, slice: typ.slice, elem: typ.elem}
		for _, f := range typ.fields {
			if !contractLists(payloadContractReaders[r.name], f.name) {
				live.fields = append(live.fields, f)
			}
		}
		for _, line := range contractCheck(r.name, engine, live, consumed) {
			t.Errorf("history reader against the engine's eventPayload: %s", line)
		}
	}

	// An engine field needs no reader. The count is for the one reading
	// the log: the fields no reader consumes are the ones history's views
	// do not show.
	var top, nested, unreadTop, unreadNested []string
	for _, path := range contractPaths(engine, "") {
		nestedField := strings.Contains(path, ".")
		if nestedField {
			nested = append(nested, path)
		} else {
			top = append(top, path)
		}
		if consumed[path] {
			continue
		}
		if nestedField {
			unreadNested = append(unreadNested, path)
		} else {
			unreadTop = append(unreadTop, path)
		}
	}
	t.Logf("no reader consumes %d of the %d fields of eventPayload (%s), and %d of its %d nested names (%s)",
		len(unreadTop), len(top), strings.Join(unreadTop, ", "), len(unreadNested), len(nested), strings.Join(unreadNested, ", "))
}

// TestPayloadContractReportsWrongReaders is the proof without a mutation of
// the engine's code: the checker reports a test-only reader with one field
// renamed and one with one field retyped, each report naming the JSON
// name, the reader and both types, and nothing else.
func TestPayloadContractReportsWrongReaders(t *testing.T) {
	c := contractNew(t)
	engine := c.engine()
	// The test-only readers are read from this file, as the package's own
	// readers are from theirs.
	_, self, _, _ := runtime.Caller(0)
	src := contractParse(t, ".", func(name string) bool { return name == filepath.Base(self) })
	for _, tc := range []struct{ reader, want string }{
		{"payloadContractRenamed", "agnet: reader payloadContractRenamed decodes int64; eventPayload has no field agnet"},
		{"payloadContractRetyped", "agent: reader payloadContractRetyped decodes string; eventPayload.agent is int64"},
	} {
		decl, ok := src.types[tc.reader]
		if !ok {
			t.Fatalf("%s is not declared in %s", tc.reader, filepath.Base(self))
		}
		got := contractCheck(tc.reader, engine, c.readerNamed(src, tc.reader, decl), nil)
		if len(got) != 1 || got[0] != tc.want {
			t.Errorf("%s against eventPayload reports %d lines:\n%s\nwant exactly one:\n%s", tc.reader, len(got),
				strings.Join(got, "\n"), tc.want)
		}
	}
}

// contractKind is the kind of JSON value a Go type stands for, as far as
// decoding into it goes.
type contractKind int

const (
	contractNumber    contractKind = iota // an integer or a float: a JSON number
	contractString                        // a string kind, or time.Time: a JSON string
	contractBool                          // a JSON bool
	contractStruct                        // a JSON object, decoded field by field
	contractRaw                           // json.RawMessage: any value
	contractAny                           // a type with UnmarshalJSON, or an empty interface: any value
	contractUnmodeled                     // a type these tests cannot follow; name says which
)

// contractType is one Go type as its source declares it, reduced to what
// decoding needs. A pointer decodes as its value and is dropped. A slice
// stays one: encoding/json decodes an array into a slice and into nothing
// else, and a value that is no array into no slice.
type contractType struct {
	name   string // as a report prints it
	kind   contractKind
	slice  bool
	elem   *contractType // of a slice
	fields []contractField
}

// contractField is one struct field by its JSON name.
type contractField struct {
	name string
	typ  *contractType
}

// field is the field of a JSON name, or nil.
func (t *contractType) field(name string) *contractField {
	for i := range t.fields {
		if t.fields[i].name == name {
			return &t.fields[i]
		}
	}
	return nil
}

// notModeled is a type these tests cannot follow.
func notModeled(format string, args ...any) *contractType {
	return &contractType{name: fmt.Sprintf(format, args...), kind: contractUnmodeled}
}

// contractCheck reports every name reader lacks in the engine's payload
// or whose engine type would not decode into the reader's: the same kind
// once pointers are dropped and slices paired — a number into a number, a
// string into a string or a type that unmarshals from one, a bool into a
// bool, a struct by its names, anything into json.RawMessage. It walks
// structs and slices of structs on both sides; a reader's nested names
// need only exist in the engine's nested type. consumed collects the paths
// of the engine fields the reader names.
func contractCheck(reader string, engine, want *contractType, consumed map[string]bool) []string {
	var out []string
	contractWalk(&out, reader, "", "eventPayload", engine, want, consumed)
	return out
}

// contractWalk compares want, the reader's type under path, with have,
// the engine's type of the same name, which where names in full:
// eventPayload, eventPayload.prompt. have is nil when the engine lacks
// the name.
func contractWalk(out *[]string, reader, path, where string, have, want *contractType, consumed map[string]bool) {
	if want.kind == contractAny || want.kind == contractRaw {
		return // encoding/json hands these any value
	}
	switch {
	case have == nil:
		*out = append(*out, fmt.Sprintf("%s: reader %s decodes %s; eventPayload has no field %s", path, reader, want.name, path))
	case want.kind == contractUnmodeled:
		*out = append(*out, fmt.Sprintf("%s: reader %s decodes %s, a type the contract test does not model", path, reader, want.name))
	case have.kind == contractUnmodeled:
		*out = append(*out, fmt.Sprintf("%s: %s is %s, which the contract test does not model", path, where, have.name))
	case want.slice != have.slice:
		*out = append(*out, fmt.Sprintf("%s: reader %s decodes %s; %s is %s", path, reader, want.name, where, have.name))
	case want.slice:
		contractWalk(out, reader, path, where, have.elem, want.elem, consumed)
	case want.kind != have.kind:
		*out = append(*out, fmt.Sprintf("%s: reader %s decodes %s; %s is %s", path, reader, want.name, where, have.name))
	case want.kind == contractStruct:
		for _, f := range want.fields {
			name, inner := f.name, where+"."+f.name
			if path != "" {
				name = path + "." + f.name
			}
			var typ *contractType
			if e := have.field(f.name); e != nil {
				typ = e.typ
				if consumed != nil {
					consumed[name] = true
				}
			}
			contractWalk(out, reader, name, inner, typ, f.typ, consumed)
		}
	}
}

// contractPaths is every field of a struct type by its path, through
// pointers, slices and nested structs, nested names with a dot: agent,
// prompt.template, removed.reason.
func contractPaths(t *contractType, prefix string) []string {
	var out []string
	for _, f := range t.fields {
		path := f.name
		if prefix != "" {
			path = prefix + "." + f.name
		}
		out = append(out, path)
		inner := f.typ
		if inner.slice {
			inner = inner.elem
		}
		if inner.kind == contractStruct {
			out = append(out, contractPaths(inner, path)...)
		}
	}
	return out
}

// contractLists says whether names holds name.
func contractLists(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}

// contractNamed is a package's type declaration: what it is declared as,
// and the imports of the file that declares it.
type contractNamed struct {
	expr    ast.Expr
	imports map[string]string // a package's local name → its import path
}

// contractSource is one package as these tests read it: its files, its
// named types and the JSON methods on them.
type contractSource struct {
	fset    *token.FileSet
	files   []*ast.File
	imports []map[string]string // of each file
	types   map[string]contractNamed
	methods map[string]map[string]bool // a type's own JSON methods
}

// contractProductionFiles keeps a package's non-test files.
func contractProductionFiles(name string) bool { return !strings.HasSuffix(name, "_test.go") }

// contractParse reads the files of dir that keep names. A file that does
// not parse ends the test: the contract cannot read past a syntax error.
func contractParse(t *testing.T, dir string, keep func(name string) bool) *contractSource {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := &contractSource{fset: token.NewFileSet(),
		types: map[string]contractNamed{}, methods: map[string]map[string]bool{}}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || !keep(e.Name()) {
			continue
		}
		path := filepath.Join(dir, e.Name())
		f, err := parser.ParseFile(s.fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		s.add(f)
	}
	return s
}

func (s *contractSource) add(f *ast.File) {
	imports := map[string]string{}
	for _, imp := range f.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		name := path[strings.LastIndex(path, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		imports[name] = path
	}
	s.files = append(s.files, f)
	s.imports = append(s.imports, imports)
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.GenDecl:
			if d.Tok != token.TYPE {
				continue
			}
			for _, spec := range d.Specs {
				ts := spec.(*ast.TypeSpec)
				s.types[ts.Name.Name] = contractNamed{expr: ts.Type, imports: imports}
			}
		case *ast.FuncDecl:
			if method := contractJSONMethod(d); method != "" {
				name := contractReceiver(d.Recv.List[0].Type)
				if s.methods[name] == nil {
					s.methods[name] = map[string]bool{}
				}
				s.methods[name][method] = true
			}
		}
	}
}

// contractJSONMethod names the JSON method a declaration is, or "".
func contractJSONMethod(d *ast.FuncDecl) string {
	if d.Recv == nil || len(d.Recv.List) == 0 {
		return ""
	}
	switch d.Name.Name {
	case "MarshalJSON", "MarshalText", "UnmarshalJSON", "UnmarshalText":
		return d.Name.Name
	}
	return ""
}

// contractReceiver is the type name a method is declared on.
func contractReceiver(x ast.Expr) string {
	switch x := x.(type) {
	case *ast.StarExpr:
		return contractReceiver(x.X)
	case *ast.Ident:
		return x.Name
	case *ast.IndexExpr:
		return contractReceiver(x.X) // a generic type
	case *ast.IndexListExpr:
		return contractReceiver(x.X)
	}
	return ""
}

// contractJSONName is the name encoding/json gives a struct field: its
// tag's name, else its own. keep is false for json:"-". An embedded type
// is named by what it embeds: its fields are promoted, which these tests
// do not follow, so a reader carrying one is reported.
func contractJSONName(f *ast.Field) (name string, keep bool) {
	tag := ""
	if f.Tag != nil {
		if raw, err := strconv.Unquote(f.Tag.Value); err == nil {
			tag, _, _ = strings.Cut(reflect.StructTag(raw).Get("json"), ",")
		}
	}
	if tag == "-" {
		return "", false
	}
	if tag != "" {
		return tag, true
	}
	if len(f.Names) == 0 {
		return "embedded " + types.ExprString(f.Type), true
	}
	return f.Names[0].Name, true
}

// contractModule is the repository's module: its import path and root.
type contractModule struct{ path, root string }

// contractModuleOf finds the module above the test's directory.
func contractModuleOf(t *testing.T) contractModule {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		b, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		if err == nil {
			for _, line := range strings.Split(string(b), "\n") {
				if f := strings.Fields(line); len(f) == 2 && f[0] == "module" {
					return contractModule{path: f[1], root: dir}
				}
			}
			t.Fatalf("%s: go.mod names no module", dir)
		}
		if parent := filepath.Dir(dir); parent != dir {
			dir = parent
			continue
		}
		t.Fatal("no go.mod above the test's directory")
	}
}

// dirOf is the directory an import path of this module names, or "".
func (m contractModule) dirOf(importPath string) string {
	rest, ok := strings.CutPrefix(importPath, m.path+"/")
	if !ok {
		return ""
	}
	return filepath.Join(m.root, filepath.FromSlash(rest))
}

// contractResolver turns the source's type expressions into contractTypes.
type contractResolver struct {
	t       *testing.T
	module  contractModule
	sources map[string]*contractSource // every package read so far, by directory
	reader  bool                       // the side being reduced: a reader's type, else the engine's
}

func contractNew(t *testing.T) *contractResolver {
	return &contractResolver{t: t, module: contractModuleOf(t), sources: map[string]*contractSource{}}
}

// source is a package of the module, parsed once.
func (c *contractResolver) source(dir string) *contractSource {
	if s, ok := c.sources[dir]; ok {
		return s
	}
	s := contractParse(c.t, dir, contractProductionFiles)
	c.sources[dir] = s
	return s
}

// engine is the engine's eventPayload.
func (c *contractResolver) engine() *contractType {
	src := c.source(filepath.Join(c.module.root, "internal", "engine"))
	decl, ok := src.types["eventPayload"]
	if !ok {
		c.t.Fatal("internal/engine declares no eventPayload")
	}
	c.reader = false
	t := c.named(src, "eventPayload", decl, nil)
	if t.kind != contractStruct {
		c.t.Fatalf("eventPayload is not a struct the contract test reads: %s", t.name)
	}
	return t
}

// contractSite is one json.Unmarshal of a package's files.
type contractSite struct {
	pos  string   // file:line
	fn   string   // the function it sits in
	arg  string   // what it decodes, as written
	file int      // the file's index in its source
	expr ast.Expr // the type it decodes into; nil when the source does not say
}

// contractReader is one reader of event payloads: the type its decodes
// share, and where they are.
type contractReader struct {
	name  string // a named type by its name, an anonymous struct by its function
	sites []contractSite
	expr  ast.Expr
}

// contractReadersOf is the package's readers: one per type its
// json.Unmarshal calls decode into. Two readers of one name whose types
// differ end the test, since no name could tell them apart.
func contractReadersOf(t *testing.T, s *contractSource) []contractReader {
	t.Helper()
	var out []contractReader
	for _, site := range contractSites(t, s) {
		if site.expr == nil {
			t.Fatalf("%s: json.Unmarshal(%s) decodes into a variable whose type the source does not give", site.pos, site.arg)
		}
		name := site.fn
		if id, ok := site.expr.(*ast.Ident); ok {
			name = id.Name
		}
		i := -1
		for j, r := range out {
			if r.name == name {
				i = j
			}
		}
		if i < 0 {
			out = append(out, contractReader{name: name, sites: []contractSite{site}, expr: site.expr})
			continue
		}
		a, aOK := out[i].expr.(*ast.Ident)
		b, bOK := site.expr.(*ast.Ident)
		if !(out[i].expr == site.expr || aOK && bOK && a.Name == b.Name) {
			t.Fatalf("%s: two readers named %s decode different types (%s and %s)", site.pos, name,
				types.ExprString(out[i].expr), types.ExprString(site.expr))
		}
		out[i].sites = append(out[i].sites, site)
	}
	return out
}

// contractSites is every json.Unmarshal of the package's files, in source
// order. A variable is found in the declarations that precede it in the
// open blocks, as Go scopes it.
func contractSites(t *testing.T, s *contractSource) []contractSite {
	t.Helper()
	var sites []contractSite
	for i, f := range s.files {
		top := map[string]ast.Expr{}
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				for _, n := range vs.Names {
					top[n.Name] = vs.Type
				}
			}
		}
		scopes := []map[string]ast.Expr{top}
		var opened []bool // for each node entered: whether it opened a block
		fn := ""
		ast.Inspect(f, func(n ast.Node) bool {
			if n == nil { // a node's children are walked: its block, if any, closes
				last := len(opened) - 1
				block := opened[last]
				opened = opened[:last]
				if block {
					scopes = scopes[:len(scopes)-1]
				}
				return true
			}
			opened = append(opened, false)
			switch n := n.(type) {
			case *ast.BlockStmt:
				opened[len(opened)-1] = true
				scopes = append(scopes, map[string]ast.Expr{})
			case *ast.FuncDecl:
				fn = n.Name.Name
			case *ast.DeclStmt:
				gd, ok := n.Decl.(*ast.GenDecl)
				if !ok || gd.Tok != token.VAR {
					break
				}
				for _, spec := range gd.Specs {
					vs := spec.(*ast.ValueSpec)
					for _, name := range vs.Names {
						scopes[len(scopes)-1][name.Name] = vs.Type
					}
				}
			case *ast.CallExpr:
				sel, ok := n.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "Unmarshal" || len(n.Args) != 2 {
					break
				}
				if id, ok := sel.X.(*ast.Ident); !ok || s.imports[i][id.Name] != "encoding/json" {
					break
				}
				site := contractSite{pos: s.fset.Position(n.Pos()).String(), fn: fn,
					arg: types.ExprString(n.Args[0]), file: i}
				if u, ok := n.Args[1].(*ast.UnaryExpr); ok && u.Op == token.AND {
					if id, ok := u.X.(*ast.Ident); ok {
						for j := len(scopes) - 1; j >= 0; j-- {
							if expr, ok := scopes[j][id.Name]; ok {
								site.expr = expr
								break
							}
						}
					}
				}
				sites = append(sites, site)
			}
			return true
		})
	}
	return sites
}

// readerType is the type a reader decodes into, as the file of its first
// decode imports it.
func (c *contractResolver) readerType(src *contractSource, r contractReader) *contractType {
	return c.readerNamed(src, r.name, contractNamed{expr: r.expr, imports: src.imports[r.sites[0].file]})
}

// readerNamed is the type a reader declares, by its declaration.
func (c *contractResolver) readerNamed(src *contractSource, name string, decl contractNamed) *contractType {
	c.reader = true
	t := c.typeOf(src, decl.imports, decl.expr, nil)
	if t.kind == contractUnmodeled {
		c.t.Fatalf("reader %s decodes %s, a type the contract test does not model", name, t.name)
	}
	return t
}

// typeOf reduces a type expression. What it cannot follow becomes
// contractUnmodeled instead of an error: an engine field no reader names
// is never compared, so a kind these tests do not model breaks nothing
// until a reader reads it. stack holds the named types being reduced, so a
// recursive type is an empty shell and not a loop.
func (c *contractResolver) typeOf(s *contractSource, imports map[string]string, e ast.Expr, stack []string) *contractType {
	switch e := e.(type) {
	case *ast.StarExpr:
		return c.typeOf(s, imports, e.X, stack) // a pointer decodes as its value
	case *ast.ParenExpr:
		return c.typeOf(s, imports, e.X, stack)
	case *ast.ArrayType:
		if e.Len != nil {
			return notModeled("%s", types.ExprString(e)) // an array
		}
		if b, ok := e.Elt.(*ast.Ident); ok && (b.Name == "byte" || b.Name == "uint8") {
			return notModeled("%s", types.ExprString(e)) // a []byte, which marshals as text
		}
		elem := c.typeOf(s, imports, e.Elt, stack)
		if elem.kind == contractUnmodeled {
			return notModeled("%s: %s", types.ExprString(e), elem.name)
		}
		return &contractType{name: "[]" + elem.name, kind: elem.kind, slice: true, elem: elem}
	case *ast.StructType:
		return c.structOf(s, imports, e, stack)
	case *ast.InterfaceType:
		if len(e.Methods.List) == 0 {
			return &contractType{name: "any", kind: contractAny}
		}
	case *ast.Ident:
		switch e.Name {
		case "string":
			return &contractType{name: "string", kind: contractString}
		case "bool":
			return &contractType{name: "bool", kind: contractBool}
		case "int", "int8", "int16", "int32", "int64", "uint", "uint8", "uint16", "uint32", "uint64",
			"uintptr", "byte", "rune", "float32", "float64":
			return &contractType{name: e.Name, kind: contractNumber}
		case "any":
			return &contractType{name: "any", kind: contractAny}
		}
		if decl, ok := s.types[e.Name]; ok {
			return c.named(s, e.Name, decl, stack)
		}
	case *ast.SelectorExpr:
		pkg, ok := e.X.(*ast.Ident)
		if !ok {
			break
		}
		path := imports[pkg.Name]
		switch {
		case path == "time" && e.Sel.Name == "Time":
			return &contractType{name: "time.Time", kind: contractString} // it unmarshals from a JSON string
		case path == "encoding/json" && e.Sel.Name == "RawMessage":
			return &contractType{name: "json.RawMessage", kind: contractRaw}
		}
		if dir := c.module.dirOf(path); dir != "" {
			other := c.source(dir)
			if decl, ok := other.types[e.Sel.Name]; ok {
				return c.named(other, e.Sel.Name, decl, stack)
			}
		}
	}
	return notModeled("%s", types.ExprString(e))
}

// named reduces a named type: a method that lets encoding/json encode or
// decode it comes first, then what it is declared as.
func (c *contractResolver) named(s *contractSource, name string, decl contractNamed, stack []string) *contractType {
	if m := s.methods[name]; m != nil {
		switch {
		case c.reader && m["UnmarshalJSON"]:
			return &contractType{name: name, kind: contractAny}
		case c.reader && m["UnmarshalText"]:
			return &contractType{name: name, kind: contractString} // from a JSON string only
		case !c.reader && m["MarshalJSON"]:
			return notModeled("%s has MarshalJSON: its JSON is its own", name)
		case !c.reader && m["MarshalText"]:
			return &contractType{name: name, kind: contractString}
		}
	}
	for _, seen := range stack {
		if seen == name {
			return &contractType{name: name, kind: contractAny}
		}
	}
	t := c.typeOf(s, decl.imports, decl.expr, append(stack, name))
	if t.kind == contractUnmodeled {
		return notModeled("%s: %s", name, t.name)
	}
	t.name = name
	return t
}

// structOf is a struct by its fields' JSON names.
func (c *contractResolver) structOf(s *contractSource, imports map[string]string, e *ast.StructType, stack []string) *contractType {
	t := &contractType{name: "struct", kind: contractStruct}
	for _, f := range e.Fields.List {
		name, keep := contractJSONName(f)
		if !keep {
			continue
		}
		typ := c.typeOf(s, imports, f.Type, stack)
		if len(f.Names) == 0 {
			t.fields = append(t.fields, contractField{name: name, typ: typ})
			continue
		}
		for range f.Names {
			t.fields = append(t.fields, contractField{name: name, typ: typ})
		}
	}
	return t
}
