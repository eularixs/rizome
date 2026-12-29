// Package model holds the database-neutral schema model: nodes, their IDs
// and the annotations attached to them. Parsing SQL into this model is the
// adapter's job; this package only defines what the result looks like.
package model

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Kind is the type of a schema object.
type Kind string

// P0 node kinds.
const (
	KindSchema     Kind = "schema"
	KindExtension  Kind = "extension"
	KindTable      Kind = "table"
	KindColumn     Kind = "column"
	KindConstraint Kind = "constraint"
	KindFK         Kind = "fk"
	KindIndex      Kind = "index"
	KindView       Kind = "view"
	KindFunction   Kind = "function"
	KindTrigger    Kind = "trigger"
	KindEnum       Kind = "enum"
	KindDomain     Kind = "domain"
	KindSequence   Kind = "sequence"
	KindMatview    Kind = "matview"
	KindProcedure  Kind = "procedure"
	KindPolicy     Kind = "policy"

	KindPublication Kind = "publication"
	KindCustom      Kind = "custom"
)

// Kinds lists every supported kind.
var Kinds = []Kind{KindSchema, KindExtension, KindTable, KindColumn, KindConstraint, KindFK, KindIndex, KindView, KindFunction, KindTrigger,
	KindEnum, KindDomain, KindSequence, KindMatview, KindProcedure, KindPolicy, KindPublication, KindCustom}

// Requirement is a server requirement checked at plan time (@rizome:requires).
type Requirement struct {
	SQL     string `json:"sql"`
	Message string `json:"message"`
}

// Pos is a location in a state file.
type Pos struct {
	File string `json:"file,omitempty"` // slash-separated, relative to the project root
	Line int    `json:"line,omitempty"` // 1-based
}

func (p Pos) String() string {
	if p.Line == 0 {
		return p.File
	}
	return fmt.Sprintf("%s:%d", p.File, p.Line)
}

// Node is one schema object.
type Node struct {
	ID     string
	Kind   Kind
	Schema string
	Name   string // object name; for columns and table-scoped objects, the table
	Sub    string // column/constraint/trigger name under Name, else empty
	Parent string // owning node ID (table for columns, constraints, FKs, triggers), else empty
	Pos    Pos

	// Annotations.
	Feature     string
	Uses        []string
	Online      bool
	Requires    []Requirement
	Gates       []Requirement
	RenamedFrom string
	Expand      *Expand
	Custom      *Custom
	Roles       []string
	Partitioned bool
	PartitionOf string

	// Stmt is the statement that creates this node. Columns and constraints
	// share their table's statement.
	Stmt *Statement
}

type Expand struct {
	From, Using string
}

// Custom is the SQL of a custom node (tier 2). The node has no Statement.
type Custom struct {
	Apply  []string
	Check  string
	Remove []string
}

// Statement is one SQL statement from a state file.
type Statement struct {
	Pos   Pos
	SQL   string // exact source text, without trailing semicolon
	Nodes []*Node
	Grant *Grant // set for GRANT, REVOKE and row level security statements, which create no node
}

// Grant is a GRANT or REVOKE that sets privileges on existing nodes, or an
// ALTER TABLE that switches row level security. It is part of the end state:
// it is in the hash of the node it changes (FN-6).
type Grant struct {
	Targets []string // node IDs
	Roles   []string // grantees other than PUBLIC
	Revoke  bool
	RLS     string
}

// ID builds a node ID: kind:schema.object(.sub).
func ID(k Kind, schema, name, sub string) string {
	if k == KindSchema || k == KindPublication || k == KindCustom {
		return string(k) + ":" + name // schema:billing
	}
	id := string(k) + ":" + schema + "." + name
	if sub != "" {
		id += "." + sub
	}
	return id
}

var (
	idRe       = regexp.MustCompile(`^([a-z]+):([^.\s]+)\.([^\s]+)$`)
	schemaIDRe = regexp.MustCompile(`^(schema|publication|custom):[^.\s]+$`)
)

// ParseID validates a node ID and returns its kind.
func ParseID(id string) (Kind, bool) {
	if m := schemaIDRe.FindStringSubmatch(id); m != nil {
		return Kind(m[1]), true
	}
	m := idRe.FindStringSubmatch(id)
	if m == nil || !slices.Contains(Kinds, Kind(m[1])) {
		return "", false
	}
	return Kind(m[1]), true
}

// Schema is every statement and node parsed from a project's state files.
type Schema struct {
	Statements []*Statement
	Grants     []*Statement // GRANT/REVOKE, run after every CREATE
	Nodes      map[string]*Node
}

// NewSchema returns an empty schema.
func NewSchema() *Schema { return &Schema{Nodes: map[string]*Node{}} }

// Add registers a statement and its nodes. A node ID defined twice is an error.
func (s *Schema) Add(st *Statement) *Error {
	if st.Grant != nil {
		s.Grants = append(s.Grants, st)
		return nil
	}
	for _, n := range st.Nodes {
		if prev, ok := s.Nodes[n.ID]; ok {
			return &Error{Code: CodeDuplicateNode, Node: n.ID, Pos: n.Pos,
				Msg: "node is already defined at " + prev.Pos.String(),
				Fix: "remove one of the two definitions"}
		}
	}
	for _, n := range st.Nodes {
		n.Stmt = st
		s.Nodes[n.ID] = n
	}
	s.Statements = append(s.Statements, st)
	return nil
}

// IDs returns every node ID, sorted.
func (s *Schema) IDs() []string {
	ids := make([]string, 0, len(s.Nodes))
	for id := range s.Nodes {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// Stable error codes (AG-6). Never rename one; add new ones.
const (
	CodeSyntax              = "SYNTAX"
	CodeForbiddenStatement  = "FORBIDDEN_STATEMENT"
	CodeUnsupportedStmt     = "UNSUPPORTED_STATEMENT"
	CodeUnknownAnnotation   = "UNKNOWN_ANNOTATION"
	CodeUnsupportedAnnot    = "UNSUPPORTED_ANNOTATION"
	CodeBadAnnotation       = "BAD_ANNOTATION"
	CodeMisplacedAnnotation = "MISPLACED_ANNOTATION"
	CodeDanglingAnnotation  = "DANGLING_ANNOTATION"
	CodeDuplicateNode       = "DUPLICATE_NODE"
	CodeUnnamedObject       = "UNNAMED_OBJECT"
)

// Error is a user-facing error: code, node, location, message and fix.
type Error struct {
	Code string `json:"code"`
	Node string `json:"node,omitempty"`
	Pos  Pos    `json:"pos"`
	Msg  string `json:"message"`
	Fix  string `json:"fix,omitempty"` // what to do next, ideally a command or file edit
}

func (e *Error) Error() string {
	s := e.Code + ": "
	if e.Pos.File != "" {
		s += e.Pos.String() + ": "
	}
	if e.Node != "" {
		s += e.Node + ": "
	}
	s += e.Msg
	if e.Fix != "" {
		s += " (fix: " + e.Fix + ")"
	}
	return s
}

// Errors collects several errors so a run reports all of them at once.
type Errors []*Error

func (es Errors) Error() string {
	lines := make([]string, len(es))
	for i, e := range es {
		lines[i] = e.Error()
	}
	return strings.Join(lines, "\n")
}
