package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// Check the CLI wiring without creating a node, opening a database, or
// invoking an append. The merge had two unrelated positional bools.
func TestAppendFlagsUseDistinctNamedOptions(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		fn, ok := call.Fun.(*ast.Ident)
		if !ok || fn.Name != "appendDays" {
			return true
		}
		calls++
		if len(call.Args) != 4 {
			t.Fatalf("appendDays argument count: %d", len(call.Args))
		}
		opts, ok := call.Args[3].(*ast.CompositeLit)
		if !ok {
			t.Fatal("appendDays must use named options, not a positional bool")
		}
		want := map[string]string{"Supply": "daysSupply", "SlashScan": "daysAppendSlash"}
		stale := false
		for _, field := range opts.Elts {
			kv, ok := field.(*ast.KeyValueExpr)
			if !ok {
				t.Fatal("append options must be named")
			}
			key, ok := kv.Key.(*ast.Ident)
			if !ok {
				t.Fatal("option key must be an identifier")
			}
			if key.Name == "Stale" {
				lit, ok := kv.Value.(*ast.CompositeLit)
				if !ok || len(lit.Elts) != 3 {
					t.Fatal("Stale must name all three settings")
				}
				settings := map[string]string{"Budget": "daysStaleBudget", "Rows": "daysStaleRows", "Held": "daysStaleHeld"}
				for _, e := range lit.Elts {
					pair := e.(*ast.KeyValueExpr)
					name := pair.Key.(*ast.Ident).Name
					value := pair.Value.(*ast.StarExpr).X.(*ast.Ident).Name
					if settings[name] != value {
						t.Fatalf("wrong stale flag for %s", name)
					}
					delete(settings, name)
				}
				if len(settings) != 0 {
					t.Fatal("missing stale settings")
				}
				stale = true
				continue
			}
			value, ok := kv.Value.(*ast.StarExpr)
			if !ok {
				t.Fatal("option must read its flag")
			}
			flag, ok := value.X.(*ast.Ident)
			if !ok || want[key.Name] == "" || want[key.Name] != flag.Name {
				t.Fatalf("wrong flag for %s", key.Name)
			}
			delete(want, key.Name)
		}
		if !stale {
			t.Fatal("missing stale options")
		}
		if len(want) != 0 {
			t.Fatalf("missing append options: %v", want)
		}
		return true
	})
	if calls != 1 {
		t.Fatalf("appendDays calls: %d, want 1", calls)
	}
}

// Check the merged orchestration as well as the call site: a conflict-free
// merge can otherwise strand the scan inside rebuildLongDays.
func TestAppenderControlsStayInAppend(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, d := range file.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch sel.Sel.Name {
			case "ScanRecentSlashes", "SetSupplyRollup", "SetStaleOptions", "AppendBalanceDays", "AppendBalanceDaysWithSlashScan":
				if fn.Name.Name != "appendDays" {
					t.Fatalf("%s stranded in %s", sel.Sel.Name, fn.Name.Name)
				}
				seen[sel.Sel.Name]++
				if strings.HasPrefix(sel.Sel.Name, "Set") {
					var field *ast.SelectorExpr
					ast.Inspect(fn.Body, func(n ast.Node) bool {
						if c, ok := n.(*ast.CallExpr); ok && c.Fun == sel {
							field, _ = c.Args[0].(*ast.SelectorExpr)
						}
						return true
					})
					if field == nil {
						t.Fatal("missing setter argument")
					}
					want := map[string]string{"SetSupplyRollup": "Supply", "SetStaleOptions": "Stale"}[sel.Sel.Name]
					if field.X.(*ast.Ident).Name != "opts" || field.Sel.Name != want {
						t.Fatalf("wrong control for %s", sel.Sel.Name)
					}
				}
			}
			return true
		})
		if fn.Name.Name != "appendDays" {
			continue
		}
		// Only the slash option may select the scan-enabled wrapper.
		gate, failure, ordinary := false, false, false
		for _, st := range fn.Body.List {
			if a, ok := st.(*ast.AssignStmt); ok && len(a.Rhs) == 1 {
				if s, ok := a.Rhs[0].(*ast.SelectorExpr); ok && s.Sel.Name == "AppendBalanceDays" {
					ordinary = a.Lhs[0].(*ast.Ident).Name == "appendRun"
				}
			}
			cond, ok := st.(*ast.IfStmt)
			if !ok {
				continue
			}
			text := func(n ast.Node, name string) bool {
				found := false
				ast.Inspect(n, func(n ast.Node) bool {
					if x, ok := n.(*ast.SelectorExpr); ok && x.Sel.Name == name {
						found = true
					}
					return true
				})
				return found
			}
			if s, ok := cond.Cond.(*ast.SelectorExpr); ok && s.X.(*ast.Ident).Name == "opts" && s.Sel.Name == "SlashScan" {
				if !text(cond.Body, "AppendBalanceDaysWithSlashScan") {
					t.Fatal("wrong enabled append method")
				}
				gate = true
			}
			ast.Inspect(cond.Cond, func(n ast.Node) bool {
				if c, ok := n.(*ast.CallExpr); ok {
					if f, ok := c.Fun.(*ast.Ident); ok && f.Name == "appendRun" {
						failure = text(cond.Body, "Exit")
					}
				}
				return true
			})
		}
		if !ordinary || !gate || !failure {
			t.Fatal("append must opt into scans separately and exit on failure")
		}
	}
	for _, name := range []string{"SetSupplyRollup", "SetStaleOptions", "AppendBalanceDays", "AppendBalanceDaysWithSlashScan"} {
		if seen[name] != 1 {
			t.Fatalf("%s calls: %d", name, seen[name])
		}
	}
}

func TestAppenderStaleCommandConflictWiring(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	ast.Inspect(file, func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		f, ok := c.Fun.(*ast.Ident)
		if !ok || f.Name != "validateStaleFlags" {
			return true
		}
		calls++
		names := map[string]bool{}
		ast.Inspect(c.Args[7], func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				names[id.Name] = true
			}
			return true
		})
		if !names["slashScan"] || !names["daysBackTail"] {
			t.Fatal("standalone scan and backward tail must conflict with stale/hold commands")
		}
		return true
	})
	if calls != 1 {
		t.Fatalf("conflict validator calls: %d", calls)
	}
}

// Exercise main's actual flag registrations. Help exits before any database
// setup, even with all the live appender flags ahead of it.
func TestAppenderActualFlags(t *testing.T) {
	if os.Getenv("APPENDER_FLAGS_HELPER") == "1" {
		for i, a := range os.Args {
			if a == "--" {
				os.Args = append([]string{os.Args[0]}, os.Args[i+1:]...)
				break
			}
		}
		main()
		return
	}
	for _, supply := range []bool{false, true} {
		for _, slash := range []bool{false, true} {
			for _, budget := range []string{"0", "50m", "-1s"} {
				t.Run(budget+"/supply="+strconv.FormatBool(supply)+"/slash="+strconv.FormatBool(slash), func(t *testing.T) {
					args := []string{"-test.run=^TestAppenderActualFlags$", "--", "--days-append", "--days-workers=4", "--days-supply-rollup=" + strconv.FormatBool(supply), "--days-stale-budget=" + budget, "--days-stale-rows=20000", "--days-stale-held", "--days-append-slash-scan=" + strconv.FormatBool(slash), "--days-stale-long=false", "--days-stale-baseline=false", "--days-stale-dry-run=false", "--days-hold-add=unused", "--days-hold-release=unused", "--days-hold-reason=test", "--days-hold-by=test", "--help"}
					cmd := exec.Command(os.Args[0], args...)
					cmd.Env = append(os.Environ(), "APPENDER_FLAGS_HELPER=1")
					out, err := cmd.CombinedOutput()
					if err != nil || !strings.Contains(string(out), "Usage of") || strings.Contains(string(out), "not defined") {
						t.Fatalf("actual flag parsing failed: %v\n%s", err, out)
					}
					for _, flag := range []string{"days-stale-long", "days-stale-baseline", "days-stale-dry-run", "days-hold-add", "days-hold-release", "days-hold-reason", "days-hold-by"} {
						if !strings.Contains(string(out), "-"+flag) {
							t.Fatalf("missing actual flag %s", flag)
						}
					}
				})
			}
		}
	}
}
