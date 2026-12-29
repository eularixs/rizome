package app

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/eularixs/rizome/internal/core/graph"
	"github.com/eularixs/rizome/internal/core/model"
)

// CodeTriggerOrder warns that renaming a trigger may change the firing order (FN-8).
const CodeTriggerOrder = "TRIGGER_ORDER"

var triggerRe = regexp.MustCompile(`(?s)^CREATE (?:CONSTRAINT )?TRIGGER (?:"(?:[^"]|"")*"|\S+) (BEFORE|AFTER|INSTEAD OF) (.+?) ON (.*)$`)

type trigger struct {
	name, table, timing, level, body string
	events                           []string
}

func readTrigger(t *graph.Tree, id string) (trigger, bool) {
	n := t.Nodes[id]
	if n == nil || n.Kind != model.KindTrigger {
		return trigger{}, false
	}
	var def struct{ Def, Enabled string }
	if json.Unmarshal(n.Def, &def) != nil {
		return trigger{}, false
	}
	m := triggerRe.FindStringSubmatch(def.Def)
	if m == nil {
		return trigger{}, false
	}
	table := strings.TrimPrefix(n.Parent, "table:")
	tg := trigger{name: strings.TrimPrefix(id, "trigger:"+table+"."), table: n.Parent, timing: m[1], level: "STATEMENT",
		body: m[1] + " " + m[2] + " " + m[3] + " " + def.Enabled}
	if strings.Contains(m[3], "FOR EACH ROW") {
		tg.level = "ROW"
	}
	for _, e := range strings.Split(m[2], " OR ") {
		if f := strings.Fields(e); len(f) > 0 {
			tg.events = append(tg.events, f[0])
		}
	}
	return tg, true
}

func (a trigger) firesWith(b trigger) bool {
	return a.table == b.table && a.timing == b.timing && a.level == b.level &&
		slices.ContainsFunc(a.events, func(e string) bool { return slices.Contains(b.events, e) })
}

func firingOrder(t *graph.Tree, of trigger) []string {
	var out []string
	for id := range t.Nodes {
		if other, ok := readTrigger(t, id); ok && of.firesWith(other) {
			out = append(out, other.name)
		}
	}
	slices.Sort(out)
	return out
}

func triggerWarnings(b *Branch) model.Errors {
	var removed, created []string
	for _, ch := range b.Changes {
		switch ch.Op {
		case "removed":
			removed = append(removed, ch.ID)
		case "created":
			created = append(created, ch.ID)
		}
	}
	slices.Sort(created)
	var out model.Errors
	used := map[string]bool{}
	for _, id := range created {
		now, ok := readTrigger(b.Cur.Tree, id)
		if !ok {
			continue
		}
		for _, old := range removed {
			was, ok := readTrigger(b.Base.Tree, old)
			if !ok || used[old] || was.table != now.table || was.body != now.body {
				continue
			}
			used[old] = true
			order := firingOrder(b.Cur.Tree, now)
			if len(order) < 2 {
				break
			}
			out = append(out, &model.Error{Code: CodeTriggerOrder, Node: id, Pos: b.pos(id),
				Msg: fmt.Sprintf("trigger %s is renamed to %s; %s %s triggers on %s fire in name order: was %s, now %s",
					was.name, now.name, now.timing, strings.Join(now.events, " OR "), now.table,
					strings.Join(firingOrder(b.Base.Tree, was), ", "), strings.Join(order, ", ")),
				Fix: "keep a name with the same place in the order, or confirm the new order is intended"})
			break
		}
	}
	return out
}
