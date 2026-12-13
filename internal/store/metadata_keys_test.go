package store

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// This is a source guard, not a runtime restriction. Trace object construction
// through local assignments, function parameters and metadata writer arguments.
// SQL JSON constructors are checked too. Existing nested SQL keys are included
// conservatively; unknown/dynamic Go keys require an explicit analyzer decision.
func TestMetadataWriterKeys(t *testing.T) {
	keys, err := metadataWriterKeys("../..")
	require.NoError(t, err)
	allowed := strings.Fields(existingMetadataWriterKeys)
	for _, key := range keys {
		require.Contains(t, allowed, key, "new metadata key %q: write a run_event instead", key)
	}
}

const existingMetadataWriterKeys = `
actions_run_id
actor
attempts
attention
base_sha
body_sha256
cancel_reason
ci_retry_validation_unavailable
comment_pending
consecutive_failures
engineer_assignment
engineer_delivery
engineer_submission_id
engineer_terminal_backend
generation
github_issue_label_projection
head_sha
herdr_workspace_close
last_attempted_at
last_edited_at
last_error
last_reconciled_at
last_reconciled_attention
last_reconciled_generation
last_reconciled_status
local_review_generation
merge_record
next_attempt_at
orchestration_generation
orchestration_mode
pr_conflict
pr_number
pr_open
pr_review_contract
pr_review_fix_limit_reason
pr_watcher
pr_watcher_delivery
pr_watcher_judgments
prepared_review_inputs
previous_block_reason
previous_pr_review_fix_rounds
previous_rounds
ready_label_event
reason
reclaimed
reset_fix_rounds
resume_history
resumed_at
review_backend
review_execution_consumed
review_execution_id
status
step_id
tmp_ignore_warning
`

type metadataSource struct {
	file *ast.File
	pkg  string
}
type metadataFunction struct {
	params  []*ast.Ident
	returns []ast.Expr
}

func metadataWriterKeys(root string) ([]string, error) {
	var sources []metadataSource
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (strings.HasPrefix(d.Name(), ".") && path != root || d.Name() == "tmp" || d.Name() == "node_modules" || d.Name() == "vendor") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err == nil {
			sources = append(sources, metadataSource{file, filepath.Dir(path)})
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	// Objects identify local variables; package-qualified names identify fields
	// and cross-file declarations. Edges point from values to their sources.
	edges := map[any][]ast.Expr{}
	setters := map[any][]ast.Expr{}
	globals := map[string]ast.Expr{}
	funcs := map[string]metadataFunction{}
	packages := map[ast.Node]string{}
	nodeID := func(expr ast.Expr, pkg string) any {
		switch x := expr.(type) {
		case *ast.Ident:
			if x.Obj != nil {
				return x.Obj
			}
			return pkg + "." + x.Name
		case *ast.SelectorExpr:
			return pkg + ".field." + x.Sel.Name
		}
		return expr
	}
	for _, source := range sources {
		ast.Inspect(source.file, func(n ast.Node) bool {
			if n != nil {
				packages[n] = source.pkg
			}
			return true
		})
		for _, decl := range source.file.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					if v, ok := spec.(*ast.ValueSpec); ok {
						for i, name := range v.Names {
							if i < len(v.Values) {
								globals[source.pkg+"."+name.Name] = v.Values[i]
							}
						}
					}
				}
			case *ast.FuncDecl:
				fn := metadataFunction{}
				for _, field := range d.Type.Params.List {
					fn.params = append(fn.params, field.Names...)
				}
				if d.Body != nil {
					ast.Inspect(d.Body, func(n ast.Node) bool {
						if r, ok := n.(*ast.ReturnStmt); ok {
							fn.returns = append(fn.returns, r.Results...)
						}
						return true
					})
				}
				funcs[source.pkg+"."+d.Name.Name] = fn
			}
		}
	}
	var roots []ast.Expr
	var scalarKeys []ast.Expr
	var sqls []string
	writeSQL := regexp.MustCompile(`(?is)(?:metadata\s*=|INSERT\s+INTO\s+agent_runs)`)
	var stringValue func(ast.Expr, string, map[ast.Expr]bool) string
	stringValue = func(expr ast.Expr, pkg string, seen map[ast.Expr]bool) string {
		if seen[expr] {
			return ""
		}
		seen[expr] = true
		switch x := expr.(type) {
		case *ast.BasicLit:
			if x.Kind == token.STRING {
				v, _ := strconv.Unquote(x.Value)
				return v
			}
		case *ast.BinaryExpr:
			if x.Op == token.ADD {
				return stringValue(x.X, pkg, seen) + stringValue(x.Y, pkg, seen)
			}
		case *ast.Ident:
			if value := globals[pkg+"."+x.Name]; value != nil {
				return stringValue(value, pkg, seen)
			}
		}
		return ""
	}
	for _, source := range sources {
		pkg := source.pkg
		ast.Inspect(source.file, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.AssignStmt:
				for i, lhs := range x.Lhs {
					for j, rhs := range x.Rhs {
						if i == j || len(x.Rhs) == 1 {
							edges[nodeID(lhs, pkg)] = append(edges[nodeID(lhs, pkg)], rhs)
							// Object aliases share later Set mutations.
							switch rhs.(type) {
							case *ast.Ident, *ast.SelectorExpr:
								edges[nodeID(rhs, pkg)] = append(edges[nodeID(rhs, pkg)], lhs)
							}
						}
					}
				}
			case *ast.ValueSpec:
				for i, name := range x.Names {
					if i < len(x.Values) {
						edges[nodeID(name, pkg)] = append(edges[nodeID(name, pkg)], x.Values[i])
					}
				}
			case *ast.KeyValueExpr:
				if key, ok := x.Key.(*ast.Ident); ok && (key.Name == "Metadata" || key.Name == "metadata") {
					roots = append(roots, x.Value)
					edges[pkg+".field."+key.Name] = append(edges[pkg+".field."+key.Name], x.Value)
				}
			case *ast.CallExpr:
				name := ""
				switch f := x.Fun.(type) {
				case *ast.Ident:
					name = f.Name
				case *ast.SelectorExpr:
					name = f.Sel.Name
					if name == "Set" && len(x.Args) > 0 {
						setters[nodeID(f.X, pkg)] = append(setters[nodeID(f.X, pkg)], x.Args[0])
						if stringValue(x.Args[0], pkg, map[ast.Expr]bool{}) == "metadata" && len(x.Args) > 1 {
							roots = append(roots, x.Args[1])
						}
					}
				}
				if fn, ok := funcs[pkg+"."+name]; ok {
					for i, param := range fn.params {
						if i < len(x.Args) {
							edges[nodeID(param, pkg)] = append(edges[nodeID(param, pkg)], x.Args[i])
						}
					}
				}
				if name == "CommandMergeMetadata" && len(x.Args) == 3 {
					roots = append(roots, x.Args[2])
				}
				// SQL write calls may pass an encoded local variable, a map or
				// an object. Trace their arguments rather than only literals.
				if name == "Exec" || name == "Query" || name == "QueryRow" || name == "reviewOne" || name == "reviewAll" || name == "reviewOneRaw" {
					for sqlIndex, arg := range x.Args {
						sql := stringValue(arg, pkg, map[ast.Expr]bool{})
						if writeSQL.MatchString(sql) {
							roots = append(roots, x.Args...)
							sqls = append(sqls, sql)
							paths := regexp.MustCompile(`(?is)jsonb_set\(\s*(?:[a-z_]+\.)?metadata[^,]*,\s*ARRAY\[\s*(\$[0-9]+|@[a-z_]+|'[^']+')`)
							parameters := sqlObjectKeyParameters(sql)
							for _, match := range paths.FindAllStringSubmatch(sql, -1) {
								parameters = append(parameters, match[1])
							}
							for _, key := range parameters {
								switch key[0] {
								case '$':
									index, _ := strconv.Atoi(key[1:])
									if sqlIndex+index < len(x.Args) {
										scalarKeys = append(scalarKeys, x.Args[sqlIndex+index])
									}
								case '@':
									for _, bind := range x.Args[sqlIndex+1:] {
										if lit, ok := bind.(*ast.CompositeLit); ok {
											for _, elt := range lit.Elts {
												if kv, ok := elt.(*ast.KeyValueExpr); ok && stringValue(kv.Key, pkg, map[ast.Expr]bool{}) == key[1:] {
													scalarKeys = append(scalarKeys, kv.Value)
												}
											}
										}
									}
								case '\'':
									sqls = append(sqls, "SELECT jsonb_build_object("+key+",NULL)")
								}
							}

						}
					}
				}
			}
			return true
		})
	}
	keys := map[string]bool{}
	addKey := func(expr ast.Expr) {
		key := stringValue(expr, packages[expr], map[ast.Expr]bool{})
		if key == "" {
			key = "<dynamic key at " + fset.Position(expr.Pos()).String() + ">"
		}
		keys[key] = true
	}
	seen := map[any]bool{}
	var visit func(ast.Expr)
	visit = func(expr ast.Expr) {
		if expr == nil {
			return
		}
		pkg := packages[expr]
		id := nodeID(expr, pkg)
		if seen[id] {
			return
		}
		seen[id] = true
		for _, key := range setters[id] {
			addKey(key)
		}
		for _, value := range edges[id] {
			visit(value)
		}
		switch x := expr.(type) {
		case *ast.CallExpr:
			name := ""
			switch f := x.Fun.(type) {
			case *ast.Ident:
				name = f.Name
			case *ast.SelectorExpr:
				name = f.Sel.Name
				if name == "Copy" {
					visit(f.X)
				}
				if name == "O" {
					for i := 0; i < len(x.Args); i += 2 {
						addKey(x.Args[i])
					}
					return
				}
				// Existing DB/JSON reads do not construct a new metadata key.
				if name == "Get" || name == "Lookup" {
					return
				}
			}
			switch name {
			case "reviewJSON", "watcherMetadata", "mergeObjects", "reviewObject", "objectOrEmpty":
				for _, arg := range x.Args {
					visit(arg)
				}
			default:
				if fn, ok := funcs[pkg+"."+name]; ok {
					for _, value := range fn.returns {
						visit(value)
					}
				}
			}
		case *ast.CompositeLit:
			if _, ok := x.Type.(*ast.MapType); ok {
				for _, elt := range x.Elts {
					if kv, ok := elt.(*ast.KeyValueExpr); ok {
						addKey(kv.Key)
					}
				}
			}
		case *ast.UnaryExpr:
			visit(x.X)
		}
	}
	var visitKey func(ast.Expr)
	keySeen := map[any]bool{}
	visitKey = func(expr ast.Expr) {
		pkg := packages[expr]
		id := nodeID(expr, pkg)
		if keySeen[id] {
			return
		}
		keySeen[id] = true
		if value := stringValue(expr, pkg, map[ast.Expr]bool{}); value != "" {
			keys[value] = true
			return
		}
		if len(edges[id]) == 0 {
			addKey(expr)
			return
		}
		for _, value := range edges[id] {
			visitKey(value)
		}
	}
	for _, key := range scalarKeys {
		visitKey(key)
	}
	for _, root := range roots {
		visit(root)
	}
	// Include SQL JSON literals, nested constructor keys conservatively, and
	// literal jsonb_set paths. SQL doubles apostrophes inside string literals.
	for _, sql := range sqls {
		for _, literal := range regexp.MustCompile(`'(?:''|[^'])*'`).FindAllString(sql, -1) {
			var object map[string]json.RawMessage
			value := strings.ReplaceAll(literal[1:len(literal)-1], "''", "'")
			if json.Unmarshal([]byte(value), &object) != nil {
				continue
			}
			for key := range object {
				keys[key] = true
			}
		}
		for _, key := range sqlObjectKeys(sql) {
			if strings.HasPrefix(key, "'") {
				keys[strings.ReplaceAll(key[1:len(key)-1], "''", "'")] = true
			}
		}
		paths := regexp.MustCompile(`(?i)jsonb_set\(\s*(?:[a-z_]+\.)?metadata\s*,\s*'\{([^},]+)`)
		for _, match := range paths.FindAllStringSubmatch(sql, -1) {
			keys[match[1]] = true
		}
	}
	result := make([]string, 0, len(keys))
	for key := range keys {
		result = append(result, key)
	}
	slices.Sort(result)
	return result, nil
}

// SQL keys may be literals or bound parameters. Ignore values, predicates and
// commas inside nested expressions while retaining each constructor's key slots.
func sqlObjectKeys(sql string) []string {
	tokens := regexp.MustCompile(`'(?:''|[^'])*'|\$[0-9]+|@[a-z_]+|[A-Za-z_][A-Za-z_0-9]*|[(),]`).FindAllString(sql, -1)
	type frame struct {
		object bool
		arg    int
	}
	var stack []frame
	var keys []string
	for i, tok := range tokens {
		switch tok {
		case "(":
			stack = append(stack, frame{object: i > 0 && strings.EqualFold(tokens[i-1], "jsonb_build_object")})
		case ")":
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		case ",":
			if len(stack) > 0 {
				stack[len(stack)-1].arg++
			}
		default:
			if len(stack) > 0 {
				f := stack[len(stack)-1]
				if f.object && f.arg%2 == 0 && strings.ContainsAny(tok[:1], "'$@") {
					keys = append(keys, tok)
				}
			}
		}
	}
	return keys
}
func sqlObjectKeyParameters(sql string) []string {
	// jsonb_set's path selects the metadata key; constructors inside its
	// payload may use runtime episode IDs. Check that path separately.
	if regexp.MustCompile(`(?i)jsonb_set\s*\(`).MatchString(sql) {
		return nil
	}
	var result []string
	for _, key := range sqlObjectKeys(sql) {
		if key[0] == '$' || key[0] == '@' {
			result = append(result, key)
		}
	}
	return result
}

func TestMetadataGuardDetectsNewWriter(t *testing.T) {
	for _, source := range []string{
		`func bad(db Store) { md := pyjson.O("unexpected_metadata_key", true); db.CommandMergeMetadata("o/r", 1, md) }`,
		`func bad(db Store) { md := pyjson.O(); alias:=md; alias.Set("unexpected_metadata_key", true); db.CommandMergeMetadata("o/r", 1, md) }`,
		`func value() *pyjson.Object { return pyjson.O("unexpected_metadata_key", true) }; func bad(db Store) { db.CommandMergeMetadata("o/r",1,value()) }`,
		`func bad(db Store) { db.UpdatePRFields("o/r",1, PRFields{Metadata:pyjson.O("unexpected_metadata_key",true)}) }`,
		`func bad(db Store) { db.Exec(ctx,"UPDATE agent_runs SET metadata=metadata || $1::jsonb",map[string]any{"unexpected_metadata_key":true}) }`,
		`const sql="UPDATE agent_runs SET metadata=metadata || jsonb_build_object('unexpected_metadata_key',true)"; func bad(db Store) { db.Exec(ctx,sql) }`,
		`func bad(db Store) { db.Exec(ctx,"UPDATE agent_runs SET metadata=metadata || '{\"cancel_reason\":\"issue closed while blocked\",\"unexpected_metadata_key\":true}'::jsonb") }`,
		`func bad(db Store) { db.Exec(ctx,"UPDATE agent_runs SET metadata=metadata || '{\"unexpected_metadata_key\":\"owner''s value\"}'::jsonb") }`,
		`func bad(db Store) { db.Exec(ctx,"UPDATE agent_runs SET metadata=jsonb_set(metadata,ARRAY[$1],$2)","unexpected_metadata_key",value) }`,
		`func bad(db Store) { db.Exec(ctx,"UPDATE agent_runs SET metadata=metadata || jsonb_build_object($1::text,true)","unexpected_metadata_key") }`,
		`const key="unexpected_metadata_key"; func bad(db Store) { db.Exec(ctx,"UPDATE agent_runs SET metadata=jsonb_set(metadata,ARRAY[@key],@value)",pgx.NamedArgs{"key":key,"value":true}) }`,
	} {
		t.Run(source, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(root, "bad.go"), []byte("package fixture;\n"+source), 0600))
			keys, err := metadataWriterKeys(root)
			require.NoError(t, err)
			require.Contains(t, keys, "unexpected_metadata_key")
			require.NotContains(t, strings.Fields(existingMetadataWriterKeys), "unexpected_metadata_key")
		})
	}
}
