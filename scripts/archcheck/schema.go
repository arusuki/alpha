package main

import (
	"go/ast"
	"go/token"
	"go/types"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

func (s *source) embeddedSchemas(g *ast.GenDecl) {
	if g.Tok != token.VAR {
		return
	}
	for _, item := range g.Specs {
		v := item.(*ast.ValueSpec)
		doc := v.Doc
		if doc == nil && len(g.Specs) == 1 {
			doc = g.Doc
		}
		if doc == nil || len(v.Names) != 1 {
			continue
		}
		for _, comment := range doc.List {
			file, ok := strings.CutPrefix(comment.Text, "//go:embed ")
			if !ok {
				continue
			}
			file = strings.TrimSpace(file)
			if plain, err := strconv.Unquote(file); err == nil {
				file = plain
			}
			if strings.HasSuffix(file, ".sql") {
				dir := path.Dir(s.files.PositionFor(v.Pos(), false).Filename)
				s.embeddedSQL[s.info.Defs[v.Names[0]]] = path.Join(dir, file)
			}
		}
	}
}

func sqlArgument(call *ast.CallExpr) (ast.Expr, string) {
	var name string
	switch v := call.Fun.(type) {
	case *ast.SelectorExpr:
		name = v.Sel.Name
	case *ast.Ident:
		// A direct helper can take a SQL statement without a DB receiver.
		if len(call.Args) > 0 {
			return call.Args[0], ""
		}
	}
	i := 0
	switch name {
	case "Exec", "Query", "QueryRow":
	case "ExecContext", "QueryContext", "QueryRowContext":
		i = 1
	default:
		return nil, ""
	}
	if len(call.Args) <= i {
		return nil, ""
	}
	return call.Args[i], name
}

type migrationEvidence struct{ version, check bool }

var (
	versionWrite   = regexp.MustCompile(`(?i)^\s*pragma\s+user_version\s*=`)
	integrityCheck = regexp.MustCompile(`(?i)^\s*pragma\s+(foreign_key_check|integrity_check)\b`)
)

func (s *source) schemaExecution(m *migrationEvidence, f *function, call *ast.CallExpr) {
	arg, op := sqlArgument(call)
	if arg == nil || op == "" {
		return
	}
	statement := s.sqlConstant(arg)
	if op != "Exec" && op != "ExecContext" {
		m.check = m.check || integrityCheck.MatchString(statement)
		return
	}
	if format, ok := arg.(*ast.CallExpr); ok && len(format.Args) > 0 && s.packageRef(format.Fun, "fmt") == "Sprintf" {
		statement = s.sqlConstant(format.Args[0])
	}
	m.version = m.version || versionWrite.MatchString(statement)
	m.check = m.check || integrityCheck.MatchString(statement)
	s.usedSchemas(f, arg, call, map[types.Object]bool{})
}

func (s *source) usedSchemas(f *function, x ast.Expr, call *ast.CallExpr, seen map[types.Object]bool) {
	x = ast.Unparen(x)
	if sum, ok := x.(*ast.BinaryExpr); ok && sum.Op == token.ADD {
		s.usedSchemas(f, sum.X, call, seen)
		s.usedSchemas(f, sum.Y, call, seen)
		return
	}
	obj := s.object(x)
	if obj == nil || seen[obj] {
		return
	}
	seen[obj] = true
	if file := s.embeddedSQL[obj]; file != "" {
		v := lexeme{file, s.line(call)}
		if !slices.Contains(f.EmbeddedFiles, v) {
			f.EmbeddedFiles = append(f.EmbeddedFiles, v)
		}
		return
	}
	for _, source := range s.values[obj] {
		if source.Pos() < call.Pos() && s.files.File(source.Pos()) == s.files.File(call.Pos()) {
			s.usedSchemas(f, source, call, seen)
		}
	}
}
