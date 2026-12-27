package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"go/ast"
	"go/importer"
	"go/parser"
	gotoken "go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Every hold of the engine's lock for writing makes the next tick derive, because stateLock's Lock
// does. So all that could make a tick miss a change is a hold that says it writes nothing derive
// reads and does, and this holds those to the two there are: the clock's step, which looks at
// everything it runs itself, and a logged read, where nothing is reached but commit.
func TestQuietHoldsWriteNoState(t *testing.T) {
	quiet := map[string]string{} // function: what it calls on the engine
	files, _ := filepath.Glob("*.go")
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		fset := gotoken.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			var calls []string
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if on, ok := sel.X.(*ast.Ident); ok && on.Name == "e" {
					calls = append(calls, sel.Sel.Name)
				}
				switch sel.Sel.Name {
				case "LockQuietly":
					quiet[fd.Name.Name] = ""
				case "rw":
					if path != "lock.go" {
						t.Errorf("%s: %s goes round stateLock", fset.Position(n.Pos()), fd.Name.Name)
					}
				case "written":
					if path != "lock.go" && fd.Name.Name != "clockStep" {
						t.Errorf("%s: %s touches stateLock.written, which is clockStep's", fset.Position(n.Pos()), fd.Name.Name)
					}
				}
				return true
			})
			if _, ok := quiet[fd.Name.Name]; ok || fd.Name.Name == "logRequest" || fd.Name.Name == "commit" {
				slices.Sort(calls)
				quiet[fd.Name.Name] = strings.Join(slices.Compact(calls), " ")
			}
		}
	}
	want := map[string]string{
		"clockStep":  "chaos derive mu now pendingHooks quiet runDue seq settled",
		"LogRead":    "logRequest mu",
		"logRequest": "commit",
		// the log and its window, which derive does not read
		"commit": "events incidents log logRemoved now retain seq subMu subs",
	}
	for fn, uses := range quiet {
		if uses != want[fn] {
			t.Errorf("%s holds the lock without saying it writes state, and uses of the engine: %q; looked at were: %q", fn, uses, want[fn])
		}
	}
	for fn := range want {
		if _, ok := quiet[fn]; !ok {
			t.Errorf("%s is no longer there: this test does not look for the right thing", fn)
		}
	}
}

// checked is a package of the repository with its types.
type checked struct {
	path  string // in the module
	files []*ast.File
	info  *types.Info
}

const module = "github.com/BudEcosystem/dc-twin/"

// checkRepository type-checks every package of the repository.
func checkRepository(t *testing.T) (*gotoken.FileSet, []checked) {
	t.Helper()
	list := exec.Command("go", "list", "-export", "-deps", "-json=ImportPath,Export,Dir,GoFiles,CgoFiles", "./...")
	list.Dir = "../.."
	var stderr bytes.Buffer
	list.Stderr = &stderr
	out, err := list.Output()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, stderr.String())
	}
	type pkg struct {
		ImportPath, Export, Dir string
		GoFiles, CgoFiles       []string
	}
	exports, ours := map[string]string{}, []pkg{}
	for dec := json.NewDecoder(bytes.NewReader(out)); ; {
		var p pkg
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		exports[p.ImportPath] = p.Export
		if strings.HasPrefix(p.ImportPath, module) {
			ours = append(ours, p)
		}
	}
	fset := gotoken.NewFileSet()
	imp := importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) { return os.Open(exports[path]) })
	var pkgs []checked
	for _, p := range ours {
		c := checked{path: strings.TrimPrefix(p.ImportPath, module), info: &types.Info{Types: map[ast.Expr]types.TypeAndValue{},
			Selections: map[*ast.SelectorExpr]*types.Selection{}, Uses: map[*ast.Ident]types.Object{}, Defs: map[*ast.Ident]types.Object{}}}
		for _, name := range append(p.GoFiles, p.CgoFiles...) {
			f, err := parser.ParseFile(fset, filepath.Join(p.Dir, name), nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			c.files = append(c.files, f)
		}
		if _, err := (&types.Config{Importer: imp, FakeImportC: true}).Check(p.ImportPath, fset, c.files, c.info); err != nil {
			t.Fatal(err)
		}
		pkgs = append(pkgs, c)
	}
	return fset, pkgs
}

// of reports whether t is one of the types, or a pointer to one; a package stands for all of its.
func of(t types.Type, which ...string) bool {
	if t == nil {
		return false
	}
	if p, ok := types.Unalias(t).(*types.Pointer); ok {
		t = p.Elem()
	}
	n, ok := types.Unalias(t).(*types.Named)
	if !ok || n.Obj().Pkg() == nil {
		return false
	}
	pkg := strings.TrimPrefix(n.Obj().Pkg().Path(), module)
	return slices.Contains(which, pkg) || slices.Contains(which, pkg+"."+n.Obj().Name())
}

// writes is what the node itself writes of the state: what is reached through a field of a type of
// those given, and through a pointer, a map or a slice, so not in a copy.
func (c checked) writes(n ast.Node, which ...string) (written []ast.Expr) {
	switch n := n.(type) {
	case *ast.AssignStmt:
		if n.Tok != gotoken.DEFINE {
			written = slices.Clone(n.Lhs)
		}
	case *ast.IncDecStmt:
		written = []ast.Expr{n.X}
	case *ast.RangeStmt:
		if n.Tok == gotoken.ASSIGN {
			written = []ast.Expr{n.Key, n.Value}
		}
	case *ast.CallExpr:
		if len(n.Args) == 0 {
			break
		}
		switch fn := n.Fun.(type) {
		case *ast.Ident:
			if c.info.Types[fn].IsBuiltin() && (fn.Name == "delete" || fn.Name == "clear" || fn.Name == "copy") {
				written = []ast.Expr{n.Args[0]}
			}
		case *ast.SelectorExpr:
			if on, ok := fn.X.(*ast.Ident); ok && (on.Name == "sort" || on.Name == "slices" && strings.HasPrefix(fn.Sel.Name, "Sort")) {
				written = []ast.Expr{n.Args[0]}
			}
		}
	}
	return slices.DeleteFunc(written, func(x ast.Expr) bool {
		field, through := false, false
		for x != nil {
			switch y := x.(type) {
			case *ast.ParenExpr:
				x = y.X
			case *ast.StarExpr:
				through, field = true, field || of(c.info.Types[y.X].Type, which...)
				x = y.X
			case *ast.IndexExpr:
				if _, array := c.info.Types[y.X].Type.Underlying().(*types.Array); !array {
					through = true
				}
				x = y.X
			case *ast.SliceExpr:
				through, x = true, y.X
			case *ast.SelectorExpr:
				if c.info.Selections[y] == nil {
					return true // another package's variable
				}
				on := c.info.Types[y.X].Type
				field = field || of(on, which...)
				if _, ptr := on.Underlying().(*types.Pointer); ptr {
					through = true
				}
				x = y.X
			default:
				return !field || !through
			}
		}
		return true
	})
}

// Outside the engine the model is written only in the function a Seed runs, under the lock for
// writing: a write in a Read, or under no lock, would be a change no tick knows of. The types say
// what is the model's, so a new field or a new adapter is looked at too. The compiler builds the
// model before there is an engine.
func TestOnlyASeedWritesTheModel(t *testing.T) {
	fset, pkgs := checkRepository(t)
	onEngine := func(c checked, n ast.Node, method string) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return false
		}
		fn, ok := call.Fun.(*ast.SelectorExpr)
		return ok && fn.Sel.Name == method && of(c.info.Types[fn.X].Type, "internal/engine.Engine")
	}
	seeds, readers := 0, 0
	for _, c := range pkgs {
		if slices.Contains([]string{"internal/engine", "internal/model", "internal/compile"}, c.path) {
			continue
		}
		for _, f := range c.files {
			var in []ast.Node // the nodes around n, and n
			ast.Inspect(f, func(n ast.Node) bool {
				if n == nil {
					in = in[:len(in)-1]
					return true
				}
				in = append(in, n)
				if onEngine(c, n, "Read") {
					readers++
				}
				for _, x := range c.writes(n, "internal/model") {
					if slices.ContainsFunc(in, func(around ast.Node) bool { return onEngine(c, around, "Seed") }) {
						seeds++
						continue
					}
					t.Errorf("%s: writes the model (%s) outside a Seed: no tick would know to look", fset.Position(x.Pos()), types.ExprString(x))
				}
				return true
			})
		}
	}
	if seeds == 0 || readers == 0 {
		t.Errorf("%d writes in a Seed and %d Reads found: this test no longer looks for the right thing", seeds, readers)
	}
	t.Logf("%d packages, %d Reads; %d writes, all in a Seed", len(pkgs), readers, seeds)

	// In the engine, what holds the lock for reading writes no state, nor does anything it calls: only
	// the log and its subscribers, for an event committed after the lock is released.
	log := []string{"e.seq", "e.events", "e.incidents", "e.subs", "e.subSeq", "e.subs[id]"}
	i := slices.IndexFunc(pkgs, func(c checked) bool { return c.path == "internal/engine" })
	c, bodies, roots := pkgs[i], map[types.Object]*ast.FuncDecl{}, []types.Object{}
	for _, f := range c.files {
		for _, decl := range f.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok && fd.Body != nil {
				bodies[c.info.Defs[fd.Name]] = fd
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					if call, ok := n.(*ast.CallExpr); ok && types.ExprString(call.Fun) == "e.mu.RLock" {
						roots = append(roots, c.info.Defs[fd.Name])
					}
					return true
				})
			}
		}
	}
	locks := len(roots)
	for seen := map[types.Object]bool{}; len(roots) > 0; {
		fn := roots[0]
		roots = roots[1:]
		fd := bodies[fn]
		if fd == nil || seen[fn] {
			continue
		}
		seen[fn] = true
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && bodies[c.info.Uses[id]] != nil {
				roots = append(roots, c.info.Uses[id])
			}
			for _, x := range c.writes(n, "internal/model", "internal/engine.Engine", "internal/engine.ActiveFault", "internal/engine.storageNodeDown") {
				if slices.Contains(log, types.ExprString(x)) {
					continue
				}
				t.Errorf("%s: %s writes %s, and is reached under the lock for reading", fset.Position(x.Pos()), fd.Name.Name, types.ExprString(x))
			}
			return true
		})
	}
	if locks == 0 {
		t.Error("nothing takes the lock for reading: this test no longer looks for the right thing")
	}
}
