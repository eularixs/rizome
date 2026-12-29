package app

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/eularixs/rizome/adapters/postgres"
	"github.com/eularixs/rizome/internal/core/graph"
	"github.com/eularixs/rizome/internal/core/model"
	"github.com/eularixs/rizome/internal/core/state"
)

// Codes for custom nodes.
const (
	CodeNoRemove   = "CUSTOM_NO_REMOVE"
	CodeNativeForm = "NATIVE_FORM_AVAILABLE"
)

func customRecords(l *Loaded, ships func(string) bool) map[string]postgres.CustomRecord {
	out := map[string]postgres.CustomRecord{}
	for id, n := range l.Schema.Nodes {
		if n.Custom == nil || l.Tree.Nodes[id] == nil || (ships != nil && !ships(id)) {
			continue
		}
		r := postgres.CustomRecord{Apply: n.Custom.Apply, Check: n.Custom.Check, Remove: n.Custom.Remove}
		for _, u := range l.Tree.Nodes[id].Uses {
			if r.Inputs == nil {
				r.Inputs = map[string]string{}
			}
			r.Inputs[u] = l.Tree.Nodes[u].Iface
		}
		out[id] = r
	}
	return out
}

type customFacts struct {
	exists map[string]bool // not recorded, but its check finds it
	gone   map[string]bool // recorded, but its check finds nothing
	repair map[string]bool // force: recorded and drifted
}

type customRun struct {
	removes, applies []string
	hazards          []postgres.Hazard
	errs             model.Errors
}

func handHazard(msg string) postgres.Hazard {
	return postgres.Hazard{Type: hazardHandWrittenSQL, Message: msg}
}

// customSteps decides which custom SQL moves old (what is applied) to next.
func customSteps(old, next map[string]postgres.CustomRecord, order []string, f customFacts) customRun {
	var r customRun
	remove := map[string]bool{}
	noRemove := func(id, what string) {
		r.errs = append(r.errs, &model.Error{Code: CodeNoRemove, Node: id,
			Msg: what + ", and the applied definition has no remove SQL",
			Fix: "add remove to the custom node and apply that change alone first, then make this change"})
	}
	apply := func(id string) {
		r.applies = append(r.applies, next[id].Apply...)
		r.hazards = append(r.hazards, handHazard("rizome compares only the check result, so what the apply SQL of "+id+" changes is not checked"))
	}
	for _, id := range order {
		n, ok := next[id]
		if !ok {
			continue
		}
		o, recorded := old[id]
		switch {
		case !recorded:
			if !f.exists[id] {
				apply(id)
			}
		case slices.Equal(o.Apply, n.Apply) && maps.Equal(o.Inputs, n.Inputs) && !f.repair[id]:
		case f.gone[id]:
			apply(id)
		case len(o.Remove) == 0:
			noRemove(id, "it must run again")
		default:
			remove[id] = true
			apply(id)
		}
	}
	for _, id := range slices.Sorted(mapKeys(old)) {
		if _, ok := next[id]; ok || f.gone[id] {
			continue
		}
		if len(old[id].Remove) == 0 {
			noRemove(id, "it is removed")
			continue
		}
		remove[id] = true
	}
	var sorted []string
	seen := map[string]bool{}
	var visit func(string)
	visit = func(id string) {
		if _, ok := old[id]; !ok || seen[id] {
			return
		}
		seen[id] = true
		for _, u := range slices.Sorted(mapKeys(old[id].Inputs)) {
			visit(u)
		}
		sorted = append(sorted, id)
	}
	for _, id := range slices.Sorted(mapKeys(old)) {
		visit(id)
	}
	for _, id := range slices.Backward(sorted) {
		if remove[id] {
			r.removes = append(r.removes, old[id].Remove...)
			r.hazards = append(r.hazards, handHazard("rizome compares only the check result, so what the remove SQL of "+id+" changes or deletes is not checked"))
		}
	}
	return r
}

func addHazards(p *postgres.Plan, hazards []postgres.Hazard) {
	for _, h := range hazards {
		if !slices.Contains(p.Hazards, h) {
			p.Hazards = append(p.Hazards, h)
		}
	}
	slices.SortFunc(p.Hazards, func(a, b postgres.Hazard) int { return strings.Compare(a.Type+a.Message, b.Type+b.Message) })
}

// withCustoms puts remove SQL before the planned statements of the
// transaction step and apply SQL after them.
func withCustoms(p *postgres.Plan, c customRun) *postgres.Plan {
	if len(c.removes)+len(c.applies) == 0 {
		return p
	}
	i := 0
	for i < len(p.Steps) && p.Steps[i].Before {
		i++
	}
	if i == len(p.Steps) || p.Steps[i].Online {
		p.Steps = slices.Insert(p.Steps, i, postgres.Step{})
	}
	s := &p.Steps[i]
	s.Statements = slices.Concat(c.removes, s.Statements, c.applies)
	if !slices.Contains(s.Hazards, hazardHandWrittenSQL) {
		s.Hazards = append(s.Hazards, hazardHandWrittenSQL)
	}
	addHazards(p, c.hazards)
	p.Recost()
	return p
}

// readCustoms runs the check queries on the target: the recorded one for a
// recorded node, else the desired one.
func readCustoms(ctx context.Context, t *postgres.Target, stored map[string]state.NodeState, next map[string]postgres.CustomRecord) (
	map[string]postgres.CustomRecord, map[string]string, customFacts, model.Errors) {
	old := map[string]postgres.CustomRecord{}
	live := map[string]string{}
	f := customFacts{exists: map[string]bool{}, gone: map[string]bool{}, repair: map[string]bool{}}
	check := func(id, query string) (string, model.Errors) {
		h, err := t.CustomState(ctx, gateTimeout, id, query)
		if err != nil {
			return "", model.Errors{{Code: postgres.CodeCustomCheck, Node: id, Msg: "the check query fails: " + serverMessage(err).Error(),
				Fix: "fix the check query; it must be one read-only SELECT"}}
		}
		return h, nil
	}
	for _, id := range slices.Sorted(mapKeys(stored)) {
		if !strings.HasPrefix(id, "custom:") {
			continue
		}
		var r postgres.CustomRecord
		if err := json.Unmarshal([]byte(stored[id].Custom), &r); err != nil {
			return nil, nil, f, model.Errors{{Code: CodeTargetDown, Node: id,
				Msg: "the recorded SQL in " + postgres.StateSchema + ".node_state cannot be read: " + err.Error()}}
		}
		old[id] = r
		h, errs := check(id, r.Check)
		if len(errs) > 0 {
			return nil, nil, f, errs
		}
		if h == "-" {
			f.gone[id] = true
		} else {
			live[id] = h
		}
	}
	for _, id := range slices.Sorted(mapKeys(next)) {
		if _, ok := stored[id]; ok {
			continue
		}
		h, errs := check(id, next[id].Check)
		if len(errs) > 0 {
			return nil, nil, f, errs
		}
		f.exists[id] = h != "-"
	}
	return old, live, f, nil
}

var nativeObjects = []string{"table", "index", "view", "materialized view", "function", "procedure", "trigger", "constraint trigger",
	"type", "domain", "sequence", "extension", "schema", "publication", "policy"}

// nativeForm names what a statement does when a state file can say it.
func nativeForm(statement string) string {
	words := strings.Fields(strings.ToLower(postgres.Words(statement)))
	s := strings.Join(words, " ") + " "
	switch {
	case len(words) == 0:
		return ""
	case words[0] == "grant" || words[0] == "revoke":
		return "privileges"
	case words[0] == "create":
		rest := strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(s, "create "), "or replace "), "unique ")
		for _, o := range nativeObjects {
			if strings.HasPrefix(rest, o+" ") {
				return "CREATE " + strings.ToUpper(o)
			}
		}
	case words[0] == "alter" && len(words) > 1 && words[1] == "table":
		switch {
		case strings.HasSuffix(s, " row level security "):
			return "row level security"
		case strings.Contains(s, " add constraint ") || strings.Contains(s, " add primary key ") || strings.Contains(s, " add foreign key "):
			return "ALTER TABLE ... ADD CONSTRAINT"
		case strings.Contains(s, " add column "):
			return "ALTER TABLE ... ADD COLUMN"
		}
	}
	return ""
}

func nativeWarning(what, node string, pos model.Pos, statements []string) *model.Error {
	var forms []string
	for _, q := range statements {
		f := nativeForm(q)
		if f == "" {
			return nil
		}
		forms = append(forms, f)
	}
	if len(forms) == 0 {
		return nil
	}
	slices.Sort(forms)
	return &model.Error{Code: CodeNativeForm, Node: node, Pos: pos,
		Msg: what + " only does what a state file can: " + strings.Join(slices.Compact(forms), ", "),
		Fix: "declare it in schema/ and let rizome plan it"}
}

func nativeWarnings(b *Branch, changes []graph.Change) model.Errors {
	var out model.Errors
	for _, ch := range changes {
		if n := b.Cur.Schema.Nodes[ch.ID]; n != nil && n.Custom != nil {
			if w := nativeWarning("the apply SQL", ch.ID, n.Pos, n.Custom.Apply); w != nil {
				out = append(out, w)
			}
		}
	}
	for _, c := range b.Own {
		if o := c.Operation; o != nil {
			statements, err := postgres.Statements(o.SQL)
			if err != nil {
				continue
			}
			if w := nativeWarning("operation "+o.Name, o.Node, model.Pos{File: c.File}, statements); w != nil {
				out = append(out, w)
			}
		}
	}
	return out
}
