package postgres

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/eularixs/rizome/internal/core/graph"
	"github.com/eularixs/rizome/internal/core/model"
	"github.com/jackc/pgx/v5/pgconn"
)

// Publication is a logical replication publication node.
type Publication struct {
	ID, Name           string
	AllTables, ViaRoot bool
	Publish, Schemas   []string
	Tables             []PublicationTable
}

// PublicationTable is one table of a publication.
type PublicationTable struct {
	Columns []string `json:"columns"`
	Table   string   `json:"table"`
	Where   string   `json:"where"`
	schema  string
	name    string
}

const hazardPublicationDropped = "PUBLICATION_DROPPED"

func (p *parser) publication(c *cursor) *model.Node {
	name, ok := c.name()
	if !ok {
		p.expected(c.peek(), "publication name")
		return nil
	}
	n := &model.Node{ID: model.ID(model.KindPublication, "", name, ""), Kind: model.KindPublication, Name: name}
	depth := 0
	for c.i < len(c.toks) {
		t := c.next()
		switch {
		case t.kind == tPunct && t.val == "(":
			depth++
		case t.kind == tPunct && t.val == ")":
			depth--
		case depth == 0 && t.is("with"):
			options, _ := c.group()
			for _, o := range options {
				if len(o) > 0 && o[0].val != "publish" && o[0].val != "publish_via_partition_root" {
					p.fail(o[0], model.CodeUnsupportedStmt, n.ID, "publication option "+o[0].val+" is not supported",
						"use publish or publish_via_partition_root")
					return nil
				}
			}
		}
	}
	return n
}

func (c *Catalog) readPublications(q func(string, func(*sql.Rows) error) error) error {
	byOID := map[int64]*Publication{}
	err := q(`SELECT p.oid::bigint, p.pubname, p.puballtables, p.pubviaroot, p.pubinsert, p.pubupdate, p.pubdelete, p.pubtruncate
		FROM pg_publication p WHERE `+notExtMember("pg_publication", "p.oid")+` ORDER BY 2`, func(r *sql.Rows) error {
		var oid int64
		var on [4]bool
		p := &Publication{Publish: []string{}, Schemas: []string{}, Tables: []PublicationTable{}}
		if err := r.Scan(&oid, &p.Name, &p.AllTables, &p.ViaRoot, &on[0], &on[1], &on[2], &on[3]); err != nil {
			return err
		}
		for i, action := range []string{"insert", "update", "delete", "truncate"} {
			if on[i] {
				p.Publish = append(p.Publish, action)
			}
		}
		p.ID = model.ID(model.KindPublication, "", p.Name, "")
		c.Publications[p.ID] = p
		c.oids[objKey{"pg_publication", oid, 0}] = p.ID
		byOID[oid] = p
		return nil
	})
	if err != nil {
		return err
	}
	filter := `'[]', ''`
	if c.Major >= 15 {
		filter = `coalesce((SELECT json_agg(a.attname ORDER BY a.attname) FROM pg_attribute a
			WHERE a.attrelid = r.prrelid AND a.attnum = ANY(r.prattrs))::text, '[]'), coalesce(pg_get_expr(r.prqual, r.prrelid), '')`
	}
	err = q(`SELECT r.oid::bigint, r.prpubid::bigint, n.nspname, c.relname, `+filter+`
		FROM pg_publication_rel r JOIN pg_class c ON c.oid = r.prrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		ORDER BY 2, 3, 4`, func(r *sql.Rows) error {
		var oid, pub int64
		var columns string
		t := PublicationTable{}
		if err := r.Scan(&oid, &pub, &t.schema, &t.name, &columns, &t.Where); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(columns), &t.Columns); err != nil {
			return err
		}
		t.Table = t.schema + "." + t.name
		if p := byOID[pub]; p != nil {
			p.Tables = append(p.Tables, t)
			slices.SortFunc(p.Tables, func(a, b PublicationTable) int { return strings.Compare(a.Table, b.Table) })
			c.oids[objKey{"pg_publication_rel", oid, 0}] = p.ID
		}
		return nil
	})
	if err != nil || c.Major < 15 {
		return err
	}
	return q(`SELECT s.oid::bigint, s.pnpubid::bigint, n.nspname FROM pg_publication_namespace s
		JOIN pg_namespace n ON n.oid = s.pnnspid ORDER BY 2, 3`, func(r *sql.Rows) error {
		var oid, pub int64
		var schema string
		if err := r.Scan(&oid, &pub, &schema); err != nil {
			return err
		}
		if p := byOID[pub]; p != nil {
			p.Schemas = append(p.Schemas, schema)
			slices.Sort(p.Schemas)
			c.oids[objKey{"pg_publication_namespace", oid, 0}] = p.ID
		}
		return nil
	})
}

func (c *Catalog) publicationNodes() {
	for _, p := range c.Publications {
		def := mustJSON(map[string]any{"all_tables": p.AllTables, "publish": p.Publish, "schemas": p.Schemas,
			"tables": p.Tables, "via_root": p.ViaRoot})
		c.Graph.Add(&graph.Node{ID: p.ID, Kind: model.KindPublication, Def: def, Iface: []byte("{}")})
		use := func(id string) {
			if c.Graph.Nodes[id] != nil {
				c.Graph.Use(p.ID, id)
			}
		}
		for _, s := range p.Schemas {
			use(model.ID(model.KindSchema, s, s, ""))
		}
		for _, t := range p.Tables {
			use(model.ID(model.KindTable, t.schema, t.name, ""))
			for _, col := range t.Columns {
				use(model.ID(model.KindColumn, t.schema, t.name, col))
			}
		}
	}
}

func (p *Publication) on() string { return "PUBLICATION " + QuoteIdent(p.Name) }

func (p *Publication) objects() string {
	var parts []string
	for i, t := range p.Tables {
		s := qname(t.schema, t.name)
		if i == 0 {
			s = "TABLE " + s
		}
		if len(t.Columns) > 0 {
			s += " (" + quoteList(t.Columns) + ")"
		}
		if t.Where != "" {
			s += " WHERE (" + t.Where + ")"
		}
		parts = append(parts, s)
	}
	if len(p.Schemas) > 0 {
		parts = append(parts, "TABLES IN SCHEMA "+quoteList(p.Schemas))
	}
	return strings.Join(parts, ", ")
}

func quoteList(names []string) string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = QuoteIdent(n)
	}
	return strings.Join(out, ", ")
}

func (p *Publication) options() string {
	return "publish = " + literal(strings.Join(p.Publish, ", ")) + ", publish_via_partition_root = " + strconv.FormatBool(p.ViaRoot)
}

func (p *Publication) createSQL() string {
	s := "CREATE " + p.on()
	if p.AllTables {
		s += " FOR ALL TABLES"
	} else if o := p.objects(); o != "" {
		s += " FOR " + o
	}
	if len(p.Publish) != 4 || p.ViaRoot {
		s += " WITH (" + p.options() + ")"
	}
	return s
}

func (c *Catalog) keptPublication(p *Publication, keep func(string) bool) *Publication {
	out := *p
	out.Schemas, out.Tables = nil, nil
	for _, s := range p.Schemas {
		if s == DefaultSchema || keep(model.ID(model.KindSchema, s, s, "")) {
			out.Schemas = append(out.Schemas, s)
		}
	}
	for _, t := range p.Tables {
		id := model.ID(model.KindTable, t.schema, t.name, "")
		dropped := slices.ContainsFunc(t.Columns, func(col string) bool {
			return !keep(model.ID(model.KindColumn, t.schema, t.name, col))
		})
		if c.Tables[id] != nil && keep(id) && !dropped {
			out.Tables = append(out.Tables, t)
		}
	}
	return &out
}

func (c *Catalog) releasePublications(to *Catalog, affected map[string]bool) (stmts, removed []string) {
	for _, id := range sortedKeys(c.Publications) {
		p := c.Publications[id]
		if to.Publications[id] == nil {
			stmts, removed = append(stmts, c.dropSQL(id)), append(removed, id)
			continue
		}
		uses := c.Graph.Uses(id)
		for _, t := range p.Tables {
			prefix := "column:" + t.Table + "."
			if slices.ContainsFunc(uses, func(u string) bool { return affected[u] && strings.HasPrefix(u, prefix) }) {
				stmts = append(stmts, "ALTER "+p.on()+" DROP TABLE "+qname(t.schema, t.name))
			}
		}
	}
	return stmts, removed
}

func unseenEntries(live, cloned, want *Publication) bool {
	if live == nil || live.createSQL() == want.createSQL() {
		return false
	}
	if cloned == nil {
		return true
	}
	return slices.ContainsFunc(live.Tables, func(t PublicationTable) bool {
		return !slices.ContainsFunc(cloned.Tables, func(o PublicationTable) bool { return o.Table == t.Table })
	}) || slices.ContainsFunc(live.Schemas, func(s string) bool { return !slices.Contains(cloned.Schemas, s) })
}

func publicationFixes(before, after, to *Catalog, live map[string]*Publication, note func(Hazard)) []planFix {
	var out []planFix
	add := func(q string) { out = append(out, planFix{sql: q}) }
	for _, id := range sortedKeys(to.Publications) {
		want, got := to.Publications[id], after.Publications[id]
		if got == nil {
			add(want.createSQL())
			continue
		}
		unseen := unseenEntries(live[id], before.Publications[id], want)
		if !unseen && got.createSQL() == want.createSQL() {
			continue
		}
		objects := want.objects()
		if got.AllTables != want.AllTables || (!want.AllTables && objects == "" && (got.objects() != "" || unseen)) {
			add("DROP " + got.on())
			add(want.createSQL())
			note(Hazard{Type: hazardPublicationDropped, Message: id + " is dropped and created again; check its subscribers"})
			continue
		}
		if got.options() != want.options() || (unseen && live[id].options() != want.options()) {
			add("ALTER " + want.on() + " SET (" + want.options() + ")")
		}
		if !want.AllTables && objects != "" && (unseen || got.objects() != objects) {
			add("ALTER " + want.on() + " SET " + objects)
		}
	}
	return out
}

func statementFailed(q string, err error, kept string) error {
	out := fmt.Errorf("%s: %w (%s)", firstLine(q), err, kept)
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "42501" && strings.Contains(q, "PUBLICATION ") {
		return fmt.Errorf("%w; publications FOR ALL TABLES or FOR TABLES IN SCHEMA need a superuser, "+
			"others need CREATE on the database and ownership of their tables", out)
	}
	return out
}
