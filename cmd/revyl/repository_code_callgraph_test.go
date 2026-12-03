package main

import (
	"go/types"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"golang.org/x/tools/go/callgraph/cha"
	"golang.org/x/tools/go/callgraph/vta"
	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

// repositoryCodeEntryPoint is the function every launch of project code goes
// through to drop REVYL_API_KEY from the child's environment: build and dev
// recipes, before-session scripts, Expo and Metro, xcodebuild and EAS.
const repositoryCodeEntryPoint = "github.com/revyl/cli/internal/repoprocess.Environment"

func TestEveryCommandThatCanRunProjectCodeConcealsTheAPIKey(t *testing.T) {
	graph := loadModuleCallGraph(t)
	reaching := graph.callersOf(t, repositoryCodeEntryPoint)

	reached := map[*cobra.Command]string{}
	var visit func(command *cobra.Command)
	visit = func(command *cobra.Command) {
		for _, handler := range []any{command.RunE, command.Run, command.PreRunE, command.PreRun} {
			if reflect.ValueOf(handler).IsNil() || isCobraDefaultHandler(handler) {
				continue
			}
			function := graph.handlerFunction(t, command, handler)
			if wrapsAnotherHandler(function) {
				function = function.Parent()
			}
			if path, ok := reaching[function]; ok {
				reached[command] = path
			}
		}
		for _, child := range command.Commands() {
			visit(child)
		}
	}
	visit(rootCmd)

	var paths []string
	for command, path := range reached {
		paths = append(paths, command.CommandPath())
		if repositoryCodeRule(command) == nil {
			t.Errorf("%s can run project code but does not move REVYL_API_KEY out of its environment first; add it to repositoryCodeRule. Call path: %s", command.CommandPath(), path)
		}
	}
	sort.Strings(paths)
	t.Logf("commands that can run project code: %q", paths)

	visit = func(command *cobra.Command) {
		if _, ok := reached[command]; !ok && command != rootCmd && repositoryCodeRule(command) != nil {
			t.Errorf("%s is in repositoryCodeRule but cannot reach %s; remove it", command.CommandPath(), repositoryCodeEntryPoint)
		}
		for _, child := range command.Commands() {
			visit(child)
		}
	}
	visit(rootCmd)
}

// moduleCallGraph holds call edges between this module's functions: static
// calls, interface and function-value calls that VTA resolves, and an edge to
// every function a function takes as a value, which stands in for callbacks
// run by other packages. Calls through a cobra handler value are left out:
// VTA merges every command's RunE, so they would join unrelated commands.
type moduleCallGraph struct {
	program   *ssa.Program
	functions map[*ssa.Function]bool
	callers   map[*ssa.Function][]*ssa.Function
}

func loadModuleCallGraph(t *testing.T) moduleCallGraph {
	t.Helper()
	mode := packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles | packages.NeedImports |
		packages.NeedTypes | packages.NeedTypesSizes | packages.NeedSyntax | packages.NeedTypesInfo
	loaded, err := packages.Load(&packages.Config{Mode: mode}, "github.com/revyl/cli/...")
	if err != nil {
		t.Fatal(err)
	}
	if packages.PrintErrors(loaded) > 0 {
		t.Fatal("loading the module's packages failed")
	}
	program, _ := ssautil.Packages(loaded, ssa.InstantiateGenerics)
	program.Build()

	functions := map[*ssa.Function]bool{}
	for function := range ssautil.AllFunctions(program) {
		if inModule(function) {
			functions[function] = true
		}
	}
	resolved := vta.CallGraph(functions, cha.CallGraph(program))

	graph := moduleCallGraph{program: program, functions: functions, callers: map[*ssa.Function][]*ssa.Function{}}
	link := func(caller, callee *ssa.Function) {
		if callee != nil && functions[callee] {
			graph.callers[callee] = append(graph.callers[callee], caller)
		}
	}
	for function := range functions {
		if node := resolved.Nodes[function]; node != nil {
			for _, edge := range node.Out {
				if common := edge.Site.Common(); common.IsInvoke() || common.StaticCallee() != nil || !isCobraHandlerType(common.Value.Type()) {
					link(function, edge.Callee.Func)
				}
			}
		}
		for _, block := range function.Blocks {
			for _, instruction := range block.Instrs {
				for _, operand := range instruction.Operands(nil) {
					if value, ok := (*operand).(*ssa.Function); ok {
						link(function, value)
					}
				}
			}
		}
		for _, anonymous := range function.AnonFuncs {
			link(function, anonymous)
		}
	}
	return graph
}

// callersOf maps every function that can call target to one call path.
func (graph moduleCallGraph) callersOf(t *testing.T, target string) map[*ssa.Function]string {
	t.Helper()
	var start *ssa.Function
	for function := range graph.functions {
		if function.String() == target {
			start = function
		}
	}
	if start == nil {
		t.Fatalf("%s is not in the module", target)
	}
	paths := map[*ssa.Function]string{start: start.Name()}
	queue := []*ssa.Function{start}
	for len(queue) > 0 {
		callee := queue[0]
		queue = queue[1:]
		for _, caller := range graph.callers[callee] {
			if _, seen := paths[caller]; !seen {
				paths[caller] = caller.String() + " -> " + paths[callee]
				queue = append(queue, caller)
			}
		}
	}
	return paths
}

func (graph moduleCallGraph) handlerFunction(t *testing.T, command *cobra.Command, handler any) *ssa.Function {
	t.Helper()
	entry := runtime.FuncForPC(reflect.ValueOf(handler).Pointer())
	file, line := entry.FileLine(entry.Entry())
	for function := range graph.functions {
		position := graph.program.Fset.Position(function.Pos())
		if position.Line == line && filepath.Clean(position.Filename) == filepath.Clean(file) && function.Synthetic == "" {
			return function
		}
	}
	t.Fatalf("%s: cannot find handler %s (%s:%s) in the call graph", command.CommandPath(), entry.Name(), file, strconv.Itoa(line))
	return nil
}

// isCobraDefaultHandler reports whether handler is cobra's own, as on the
// help command cobra adds once a test has executed rootCmd.
func isCobraDefaultHandler(handler any) bool {
	return strings.HasPrefix(runtime.FuncForPC(reflect.ValueOf(handler).Pointer()).Name(), "github.com/spf13/cobra.")
}

// wrapsAnotherHandler reports whether function calls a cobra handler it
// captured, as a closure that decorates another command's RunE does. The
// function that built it decides what it can reach.
func wrapsAnotherHandler(function *ssa.Function) bool {
	for _, block := range function.Blocks {
		for _, instruction := range block.Instrs {
			call, ok := instruction.(ssa.CallInstruction)
			if !ok {
				continue
			}
			if free, ok := call.Common().Value.(*ssa.FreeVar); ok && isCobraHandlerType(free.Type()) {
				return true
			}
		}
	}
	return false
}

func isCobraHandlerType(valueType types.Type) bool {
	signature, ok := valueType.Underlying().(*types.Signature)
	if !ok || signature.Params().Len() != 2 {
		return false
	}
	return strings.HasSuffix(signature.Params().At(0).Type().String(), "github.com/spf13/cobra.Command")
}

// inModule reports whether function belongs to this module, counting bound
// method values, method expressions and generic instances of its functions.
func inModule(function *ssa.Function) bool {
	if origin := function.Origin(); origin != nil {
		function = origin
	}
	if function.Pkg != nil {
		return strings.HasPrefix(function.Pkg.Pkg.Path(), "github.com/revyl/cli/")
	}
	object := function.Object()
	return object != nil && object.Pkg() != nil && strings.HasPrefix(object.Pkg().Path(), "github.com/revyl/cli/")
}
