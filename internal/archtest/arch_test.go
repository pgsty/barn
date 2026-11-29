// Package archtest enforces repository-wide architectural boundaries, package
// layering, canonical primitive exclusivity, and toolchain pin parity using
// only the Go standard library so it runs under `go test ./...` with zero
// third-party dependencies.
package archtest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const modulePrefix = "github.com/pgsty/barn/"

type parsedSource struct {
	relPath string
	pkgDir  string
	fset    *token.FileSet
	file    *ast.File
}

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	root := filepath.Clean(filepath.Join(wd, "..", ".."))
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("resolve repo root from %s: %v", wd, err)
	}
	return root
}

func loadProductionSources(t *testing.T, root string) []parsedSource {
	t.Helper()
	var sources []parsedSource
	for _, top := range []string{"cmd", "internal", "tools"} {
		base := filepath.Join(root, top)
		if _, err := os.Stat(base); os.IsNotExist(err) {
			continue
		}
		err := filepath.WalkDir(base, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				if strings.HasPrefix(entry.Name(), ".") || entry.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
				return nil
			}
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				return relErr
			}
			rel = filepath.ToSlash(rel)
			fset := token.NewFileSet()
			parsed, parseErr := parser.ParseFile(fset, path, nil, 0)
			if parseErr != nil {
				return parseErr
			}
			sources = append(sources, parsedSource{
				relPath: rel,
				pkgDir:  filepath.ToSlash(filepath.Dir(rel)),
				fset:    fset,
				file:    parsed,
			})
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", top, err)
		}
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].relPath < sources[j].relPath })
	return sources
}

func fileInternalImports(file *ast.File) []string {
	seen := make(map[string]struct{})
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil || !strings.HasPrefix(path, modulePrefix) {
			continue
		}
		seen[strings.TrimPrefix(path, modulePrefix)] = struct{}{}
	}
	result := make([]string, 0, len(seen))
	for pkg := range seen {
		result = append(result, pkg)
	}
	sort.Strings(result)
	return result
}

func importLocalName(t *testing.T, src parsedSource, targetPath string) (string, bool) {
	t.Helper()
	for _, spec := range src.file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil || path != targetPath {
			continue
		}
		if spec.Name != nil {
			if spec.Name.Name == "." {
				pos := src.fset.Position(spec.Pos())
				t.Errorf("%s:%d must not dot-import %q", src.relPath, pos.Line, targetPath)
				return "", false
			}
			if spec.Name.Name == "_" {
				return "", false
			}
			return spec.Name.Name, true
		}
		parts := strings.Split(path, "/")
		return parts[len(parts)-1], true
	}
	return "", false
}

func TestLayer0PackagesHaveNoInternalImports(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	sources := loadProductionSources(t, root)
	leafPackages := map[string]bool{
		"internal/activity":          true,
		"internal/diagnostics":       true,
		"internal/execx":             true,
		"internal/failure":           true,
		"internal/fsutil":            true,
		"internal/identity":          true,
		"internal/lock":              true,
		"internal/naming":            true,
		"internal/network/portalloc": true,
		"internal/network/subnet":    true,
		"internal/qmp":               true,
		"internal/spec":              true,
		"internal/version":           true,
		"internal/webclient":         true,
	}
	seen := make(map[string]bool, len(leafPackages))
	for _, src := range sources {
		if !leafPackages[src.pkgDir] {
			continue
		}
		seen[src.pkgDir] = true
		for _, imp := range fileInternalImports(src.file) {
			t.Errorf("layer-0 package %s (%s) must not import internal package %s", src.pkgDir, src.relPath, imp)
		}
	}
	for pkg := range leafPackages {
		if !seen[pkg] {
			t.Errorf("layer-0 package %s was not found", pkg)
		}
	}
}

func buildInternalImportGraph(sources []parsedSource) map[string][]string {
	sets := make(map[string]map[string]struct{})
	for _, src := range sources {
		if _, ok := sets[src.pkgDir]; !ok {
			sets[src.pkgDir] = make(map[string]struct{})
		}
		for _, imp := range fileInternalImports(src.file) {
			sets[src.pkgDir][imp] = struct{}{}
		}
	}
	graph := make(map[string][]string, len(sets))
	for pkg, deps := range sets {
		list := make([]string, 0, len(deps))
		for dep := range deps {
			list = append(list, dep)
		}
		sort.Strings(list)
		graph[pkg] = list
	}
	return graph
}

func shortestDepPath(graph map[string][]string, start, target string) []string {
	type node struct {
		pkg  string
		path []string
	}
	queue := []node{{pkg: start, path: []string{start}}}
	visited := map[string]bool{start: true}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		for _, next := range graph[current.pkg] {
			chain := append(append([]string(nil), current.path...), next)
			if next == target {
				return chain
			}
			if !visited[next] {
				visited[next] = true
				queue = append(queue, node{pkg: next, path: chain})
			}
		}
	}
	return nil
}

func TestForbiddenPackageDependencies(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	sources := loadProductionSources(t, root)
	graph := buildInternalImportGraph(sources)
	forbidden := map[string]map[string]bool{
		"internal/network/linux": {
			"internal/qemu": true, "internal/qmp": true, "internal/process": true,
			"internal/vm": true, "internal/linuxvm": true, "internal/state": true,
			"internal/image": true, "internal/config": true, "internal/macvm": true,
			"internal/setup": true,
		},
		"internal/network/darwin": {
			"internal/qemu": true, "internal/qmp": true, "internal/process": true,
			"internal/vm": true, "internal/linuxvm": true, "internal/state": true,
			"internal/image": true, "internal/config": true, "internal/macvm": true,
			"internal/setup": true,
		},
		"internal/image": {
			"internal/state": true, "internal/linuxvm": true, "internal/macvm": true,
			"internal/vm": true, "internal/qemu": true, "internal/qmp": true,
			"internal/config": true, "internal/setup": true,
		},
		"internal/process": {
			"internal/execx": true, "internal/vm": true, "internal/linuxvm": true,
			"internal/state": true,
		},
		"internal/macvm": {
			"internal/linuxvm": true, "internal/vm": true, "internal/qemu": true,
			"internal/qmp": true, "internal/cloudinit": true, "internal/config": true,
			"internal/state": true, "internal/setup": true,
		},
		"internal/provision": {
			"internal/vm": true, "internal/qemu": true, "internal/qmp": true,
			"internal/process": true, "internal/linuxvm": true, "internal/state": true,
		},
		"internal/timesync": {
			"internal/vm": true, "internal/qemu": true, "internal/qmp": true,
			"internal/process": true, "internal/linuxvm": true, "internal/state": true,
		},
		"internal/openssh": {
			"internal/vm": true, "internal/qemu": true, "internal/qmp": true,
			"internal/process": true, "internal/linuxvm": true, "internal/state": true,
			"internal/macvm": true,
		},
		"internal/setup": {
			"internal/linuxvm": true, "internal/vm": true,
			"internal/qmp": true, "internal/process": true, "internal/macvm": true,
		},
		"cmd/barn-hosts-helper": {
			"internal/vm": true, "internal/qemu": true, "internal/qmp": true,
			"internal/process": true, "internal/linuxvm": true, "internal/macvm": true,
			"internal/image": true, "internal/state": true, "internal/setup": true,
			"internal/network/linux": true, "internal/network/darwin": true,
		},
	}
	forbiddenDirect := map[string]map[string]bool{
		// internal/setup reads deployment state (which embeds qemu.Invocation),
		// so it may transitively reach internal/qemu via internal/state, but
		// must never import internal/qemu directly.
		"internal/setup": {"internal/qemu": true},
	}
	for _, src := range sources {
		if src.pkgDir == "cmd/barn-hosts-helper" {
			for _, imp := range fileInternalImports(src.file) {
				if imp != "internal/hostconfig" {
					t.Errorf("privileged helper %s may only import internal/hostconfig, got %s", src.relPath, imp)
				}
			}
		}
		if direct := forbiddenDirect[src.pkgDir]; len(direct) > 0 {
			for _, imp := range fileInternalImports(src.file) {
				if direct[imp] {
					t.Errorf("%s (%s) must not directly import %s", src.pkgDir, src.relPath, imp)
				}
			}
		}
	}
	for pkg, disallowed := range forbidden {
		if _, exists := graph[pkg]; !exists {
			t.Errorf("forbidden dependency rule references unknown package %s", pkg)
			continue
		}
		for target := range disallowed {
			if chain := shortestDepPath(graph, pkg, target); len(chain) > 0 {
				t.Errorf("%s must not depend on %s (path: %s)", pkg, target, strings.Join(chain, " -> "))
			}
		}
	}
}

func TestCommandPackageInternalImportAllowlist(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	sources := loadProductionSources(t, root)
	allowed := map[string]bool{
		"internal/activity":          true,
		"internal/config":            true,
		"internal/doctor":            true,
		"internal/execx":             true,
		"internal/failure":           true,
		"internal/fsutil":            true,
		"internal/hostconfig":        true,
		"internal/identity":          true,
		"internal/image":             true,
		"internal/linuxvm":           true,
		"internal/macvm":             true,
		"internal/network/darwin":    true,
		"internal/network/linux":     true,
		"internal/network/preflight": true,
		"internal/network/subnet":    true,
		"internal/openssh":           true,
		"internal/platform":          true,
		"internal/provision":         true,
		"internal/setup":             true,
		"internal/spec":              true,
		"internal/sshconfig":         true,
		"internal/state":             true,
		"internal/timejob":           true,
		"internal/timesync":          true,
		"internal/version":           true,
	}
	used := make(map[string]bool, len(allowed))
	for _, src := range sources {
		if src.pkgDir != "cmd/barn" {
			continue
		}
		for _, imp := range fileInternalImports(src.file) {
			if !allowed[imp] {
				t.Errorf("cmd/barn (%s) imported unapproved internal package %s; route through a domain facade", src.relPath, imp)
			}
			used[imp] = true
		}
	}
	for imp := range allowed {
		if !used[imp] {
			t.Errorf("cmd/barn allowlist contains stale package %s; remove it to keep the boundary tight", imp)
		}
	}
}

func TestHTTPClientsAreConstructedOnlyInWebclient(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	sources := loadProductionSources(t, root)
	forbiddenSelectors := map[string]bool{
		"DefaultClient":    true,
		"DefaultTransport": true,
		"Get":              true,
		"Head":             true,
		"Post":             true,
		"PostForm":         true,
	}
	for _, src := range sources {
		if src.pkgDir == "internal/webclient" {
			continue
		}
		httpIdent, ok := importLocalName(t, src, "net/http")
		if !ok {
			continue
		}
		isHTTPClientOrTransport := func(expr ast.Expr) (string, bool) {
			sel, ok := expr.(*ast.SelectorExpr)
			if !ok {
				return "", false
			}
			x, ok := sel.X.(*ast.Ident)
			if !ok || x.Name != httpIdent {
				return "", false
			}
			if sel.Sel.Name == "Client" || sel.Sel.Name == "Transport" {
				return sel.Sel.Name, true
			}
			return "", false
		}
		ast.Inspect(src.file, func(node ast.Node) bool {
			switch typed := node.(type) {
			case *ast.CompositeLit:
				if name, match := isHTTPClientOrTransport(typed.Type); match {
					pos := src.fset.Position(typed.Pos())
					t.Errorf("%s:%d constructs %s.%s directly; use internal/webclient", src.relPath, pos.Line, httpIdent, name)
				}
			case *ast.ValueSpec:
				if name, match := isHTTPClientOrTransport(typed.Type); match {
					pos := src.fset.Position(typed.Pos())
					t.Errorf("%s:%d declares %s.%s value directly; use internal/webclient", src.relPath, pos.Line, httpIdent, name)
				}
			case *ast.CallExpr:
				if fun, ok := typed.Fun.(*ast.Ident); ok && fun.Name == "new" && len(typed.Args) == 1 {
					if name, match := isHTTPClientOrTransport(typed.Args[0]); match {
						pos := src.fset.Position(typed.Pos())
						t.Errorf("%s:%d allocates new(%s.%s) directly; use internal/webclient", src.relPath, pos.Line, httpIdent, name)
					}
				}
			case *ast.SelectorExpr:
				if x, ok := typed.X.(*ast.Ident); ok && x.Name == httpIdent && forbiddenSelectors[typed.Sel.Name] {
					pos := src.fset.Position(typed.Pos())
					t.Errorf("%s:%d references %s.%s directly; use internal/webclient", src.relPath, pos.Line, httpIdent, typed.Sel.Name)
				}
			}
			return true
		})
	}
}

func TestDirectExecCommandIsRestrictedToAllowlist(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	sources := loadProductionSources(t, root)
	// Every allowlisted site requires interactive TTY control, raw stdio piping,
	// detached daemon spawning, or custom process-group cleanup that execx.Runner
	// intentionally does not wrap.
	allowlist := map[string]bool{
		"internal/execx/execx.go":         true,
		"cmd/barn/access.go":              true,
		"cmd/barn/command_mac.go":         true,
		"internal/doctor/accelerator.go":  true,
		"internal/macvm/runner.go":        true,
		"internal/macvm/transport.go":     true,
		"internal/provision/provision.go": true,
		"internal/setup/sudo.go":          true,
	}
	seen := make(map[string]bool, len(allowlist))
	for _, src := range sources {
		execIdent, ok := importLocalName(t, src, "os/exec")
		if !ok {
			continue
		}
		ast.Inspect(src.file, func(node ast.Node) bool {
			sel, ok := node.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			x, ok := sel.X.(*ast.Ident)
			if !ok || x.Name != execIdent {
				return true
			}
			if sel.Sel.Name == "Command" || sel.Sel.Name == "CommandContext" {
				if !allowlist[src.relPath] {
					pos := src.fset.Position(sel.Pos())
					t.Errorf("%s:%d calls %s.%s directly; use internal/execx.Runner", src.relPath, pos.Line, execIdent, sel.Sel.Name)
				}
				seen[src.relPath] = true
			}
			return true
		})
	}
	for path := range allowlist {
		if !seen[path] {
			t.Errorf("direct exec.Command allowlist contains stale entry %s; remove it", path)
		}
	}
}

func fileInternalImportAliases(file *ast.File) map[string]string {
	aliases := make(map[string]string)
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil || !strings.HasPrefix(path, modulePrefix) {
			continue
		}
		pkg := strings.TrimPrefix(path, modulePrefix)
		name := ""
		if spec.Name != nil {
			if spec.Name.Name == "_" || spec.Name.Name == "." {
				continue
			}
			name = spec.Name.Name
		} else {
			parts := strings.Split(path, "/")
			name = parts[len(parts)-1]
		}
		aliases[name] = pkg
	}
	return aliases
}

func collectPackageStringConstants(sources []parsedSource) map[string]map[string]string {
	consts := make(map[string]map[string]string)
	for pass := 0; pass < 8; pass++ {
		changed := false
		for _, src := range sources {
			if _, ok := consts[src.pkgDir]; !ok {
				consts[src.pkgDir] = make(map[string]string)
			}
			aliases := fileInternalImportAliases(src.file)
			ast.Inspect(src.file, func(node ast.Node) bool {
				decl, ok := node.(*ast.GenDecl)
				if !ok || decl.Tok != token.CONST {
					return true
				}
				for _, spec := range decl.Specs {
					valueSpec, ok := spec.(*ast.ValueSpec)
					if !ok || len(valueSpec.Values) == 0 {
						continue
					}
					for index, ident := range valueSpec.Names {
						if ident.Name == "_" || index >= len(valueSpec.Values) {
							continue
						}
						if val, ok := resolveStringExpr(valueSpec.Values[index], src.pkgDir, aliases, consts); ok {
							if prev, exists := consts[src.pkgDir][ident.Name]; !exists || prev != val {
								consts[src.pkgDir][ident.Name] = val
								changed = true
							}
						}
					}
				}
				return true
			})
		}
		if !changed {
			break
		}
	}
	return consts
}

func resolveStringExpr(expr ast.Expr, pkgDir string, aliases map[string]string, pkgConsts map[string]map[string]string) (string, bool) {
	switch typed := expr.(type) {
	case *ast.BasicLit:
		if typed.Kind != token.STRING {
			return "", false
		}
		value, err := strconv.Unquote(typed.Value)
		return value, err == nil
	case *ast.ParenExpr:
		return resolveStringExpr(typed.X, pkgDir, aliases, pkgConsts)
	case *ast.BinaryExpr:
		if typed.Op != token.ADD {
			return "", false
		}
		left, okL := resolveStringExpr(typed.X, pkgDir, aliases, pkgConsts)
		right, okR := resolveStringExpr(typed.Y, pkgDir, aliases, pkgConsts)
		if okL && okR {
			return left + right, true
		}
		return "", false
	case *ast.Ident:
		value, ok := pkgConsts[pkgDir][typed.Name]
		return value, ok
	case *ast.SelectorExpr:
		x, ok := typed.X.(*ast.Ident)
		if !ok {
			return "", false
		}
		targetPkg, ok := aliases[x.Name]
		if !ok {
			return "", false
		}
		value, ok := pkgConsts[targetPkg][typed.Sel.Name]
		return value, ok
	default:
		return "", false
	}
}

func TestSingleSourceEnvironmentOwnership(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	sources := loadProductionSources(t, root)
	pkgConsts := collectPackageStringConstants(sources)
	owners := map[string]string{
		"BARN_HOME":          "internal/platform/home.go",
		"BARN_REPO":          "internal/image/repository.go",
		"BARN_VMNET_ARCHIVE": "internal/setup/download.go",
	}
	seen := make(map[string]bool, len(owners))
	for _, src := range sources {
		osIdent, ok := importLocalName(t, src, "os")
		if !ok {
			continue
		}
		aliases := fileInternalImportAliases(src.file)
		ast.Inspect(src.file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok || len(call.Args) != 1 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			x, ok := sel.X.(*ast.Ident)
			if !ok || x.Name != osIdent || (sel.Sel.Name != "Getenv" && sel.Sel.Name != "LookupEnv") {
				return true
			}
			name, ok := resolveStringExpr(call.Args[0], src.pkgDir, aliases, pkgConsts)
			if !ok {
				return true
			}
			owner, owned := owners[name]
			if !owned {
				return true
			}
			if src.relPath != owner {
				pos := src.fset.Position(call.Pos())
				t.Errorf("%s:%d reads %s directly; use the canonical owner in %s", src.relPath, pos.Line, name, owner)
			} else {
				seen[name] = true
			}
			return true
		})
	}
	for name, owner := range owners {
		if !seen[name] {
			t.Errorf("expected canonical env owner %s to read %s", owner, name)
		}
	}
}

func TestHomeTildeExpansionIsSingleSourced(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	sources := loadProductionSources(t, root)
	const owner = "internal/fsutil/userpath.go"
	seenOwner := false
	for _, src := range sources {
		stringsIdent, ok := importLocalName(t, src, "strings")
		if !ok {
			continue
		}
		ast.Inspect(src.file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok || len(call.Args) != 2 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			x, ok := sel.X.(*ast.Ident)
			if !ok || x.Name != stringsIdent || (sel.Sel.Name != "HasPrefix" && sel.Sel.Name != "TrimPrefix") {
				return true
			}
			lit, ok := call.Args[1].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			if value, err := strconv.Unquote(lit.Value); err == nil && value == "~/" {
				if src.relPath != owner {
					pos := src.fset.Position(call.Pos())
					t.Errorf("%s:%d manually expands ~/; use internal/fsutil.UserPath", src.relPath, pos.Line)
				} else {
					seenOwner = true
				}
			}
			return true
		})
	}
	if !seenOwner {
		t.Errorf("expected %s to own ~/ home expansion", owner)
	}
}

func TestToolchainPinsMatchWorkflows(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	envBytes, err := os.ReadFile(filepath.Join(root, "packaging", "toolchain.env"))
	if err != nil {
		t.Fatalf("read toolchain.env: %v", err)
	}
	pins := make(map[string]string)
	for _, line := range strings.Split(string(envBytes), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("malformed toolchain.env line: %q", line)
		}
		pins[strings.TrimSpace(key)] = strings.TrimSpace(value)
	}
	patterns := []struct {
		key     string
		pattern *regexp.Regexp
	}{
		{"BARN_GO_VERSION", regexp.MustCompile(`go-version:\s*["']?([^"'\s]+)["']?`)},
		{"BARN_GORELEASER_VERSION", regexp.MustCompile(`goreleaser/goreleaser-action[\s\S]*?version:\s*["']?v([^"'\s]+)["']?`)},
		{"BARN_NFPM_VERSION", regexp.MustCompile(`github\.com/goreleaser/nfpm/v2/cmd/nfpm@v([^\s"']+)`)},
		{"BARN_DEADCODE_VERSION", regexp.MustCompile(`golang\.org/x/tools/cmd/deadcode@v([^\s"']+)`)},
		{"BARN_GOLANGCI_LINT_VERSION", regexp.MustCompile(`github\.com/golangci/golangci-lint/v2/cmd/golangci-lint@v([^\s"']+)`)},
		{"BARN_GOVULNCHECK_VERSION", regexp.MustCompile(`golang\.org/x/vuln/cmd/govulncheck@v([^\s"']+)`)},
		{"BARN_SYFT_VERSION", regexp.MustCompile(`anchore/syft/releases/download/v([^/]+)/syft_([^_]+)_`)},
	}
	workflows, err := filepath.Glob(filepath.Join(root, ".github", "workflows", "*.yml"))
	if err != nil {
		t.Fatalf("glob workflows: %v", err)
	}
	sort.Strings(workflows)
	if len(workflows) == 0 {
		t.Fatal("no workflow files found under .github/workflows")
	}
	matchedKeys := make(map[string]bool)
	for _, path := range workflows {
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatalf("read %s: %v", path, readErr)
		}
		content := string(data)
		name := filepath.Base(path)
		for _, spec := range patterns {
			want := pins[spec.key]
			if want == "" {
				t.Fatalf("toolchain.env missing %s", spec.key)
			}
			for _, match := range spec.pattern.FindAllStringSubmatch(content, -1) {
				matchedKeys[spec.key] = true
				for _, captured := range match[1:] {
					if captured != want {
						t.Errorf("%s pins %s=%q, want %q from packaging/toolchain.env", name, spec.key, captured, want)
					}
				}
			}
		}
	}
	for _, spec := range patterns {
		if !matchedKeys[spec.key] {
			t.Errorf("workflow parity check matched zero references for %s", spec.key)
		}
	}
}
